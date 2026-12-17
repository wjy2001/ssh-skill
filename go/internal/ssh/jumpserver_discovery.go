package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
	"ssh-skill/internal/types"
)

var (
	menuPrompt = regexp.MustCompile(`(?i)^(?:(?:Opt|Option|选项) *> ){1,2}$`)
	hostPrompt = regexp.MustCompile(`^(?:\[Host\]> ){1,2}$`)
	menuList   = regexp.MustCompile(`(?im)^.*\bp\b[^\n]*(?:资产|主机|服务器|assets?|hosts?)`)
	menuNext   = regexp.MustCompile(`(?i)(?:\bn\b.{0,20}(?:下一页|next page)|(?:下一页|next page).{0,20}\bn\b)`)
	menuHeader = regexp.MustCompile(`(?i)^ID +(?:\| +)?(?:主机名|名称|资产名称|hostname|name) +(?:\| +)?(?:IP|地址|address)(?: |$)`)
	menuStats  = regexp.MustCompile(`(?i)^(?:页码|当前页|page|page number) *[:：] *([0-9]+)[ ,，|]+(?:每页(?:行数|数量|条数)?|page size|per page) *[:：] *([0-9]+)[ ,，|]+(?:总页数|总页|total pages?) *[:：] *([0-9]+)[ ,，|]+(?:总数量|总数|总条数|总资产|total count|total) *[:：] *([0-9]+)$`)
	menuColor  = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	menuCursor = regexp.MustCompile(`\x1b\[[0-9;?]*[ABCDHJKhl]`)
	menuRow    = regexp.MustCompile(`^[0-9]+ +`)
)

func safeMenuToken(s string) bool {
	if s == "" || !utf8.ValidString(s) || strings.ContainsAny(s, "@#|…") || strings.Contains(s, "...") {
		return false
	}
	for _, r := range s {
		if !unicode.IsGraphic(r) || unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func validMenuAsset(a types.JumpServerAsset) bool {
	ip := net.ParseIP(a.IP)
	return safeMenuToken(a.Name) && ip != nil && ip.String() == a.IP
}

// ResolveJumpServerAsset returns only an unambiguous exact destination, never a row number.
func ResolveJumpServerAsset(assets []types.JumpServerAsset, selector string) (types.JumpServerAsset, error) {
	if !safeMenuToken(selector) {
		return types.JumpServerAsset{}, ErrConfigInvalid
	}
	var match types.JumpServerAsset
	for _, a := range assets {
		if !validMenuAsset(a) {
			return types.JumpServerAsset{}, ErrConfigInvalid
		}
		if selector == a.IP || selector == a.Name {
			if match.IP != "" {
				return types.JumpServerAsset{}, fmt.Errorf("%w: ambiguous asset", ErrConfigInvalid)
			}
			match = a
		}
	}
	if match.IP == "" {
		return types.JumpServerAsset{}, ErrServerNotFound
	}
	for _, a := range assets {
		if a != match && (a.IP == match.IP || a.Name == match.Name || a.Name == match.IP || a.IP == match.Name) {
			return types.JumpServerAsset{}, fmt.Errorf("%w: ambiguous asset", ErrConfigInvalid)
		}
	}
	return match, nil
}

// ListJumpServerAssets opens only the gateway's ordinary interactive menu.
func ListJumpServerAssets(ctx context.Context, cfg *types.ServerConfig, opts ConnectOptions) ([]types.JumpServerAsset, error) {
	if cfg == nil || cfg.JumpServer != nil || cfg.Bastion != nil || cfg.KnownHostsPath == "" || !safeMenuToken(cfg.User) {
		return nil, ErrConfigInvalid
	}
	gateway := *cfg
	if gateway.Port == 0 {
		gateway.Port = DefaultJumpServerPort
	}

	opts.Retry.MaxAttempts = 1
	ctx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()
	client, _, err := ConnectWithDiagnostics(ctx, &gateway, opts)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, kind := range []error{ErrConfigInvalid, ErrHostKeyMismatch, ErrAuthFailed, ErrConnectTimeout, ErrHandshakeTimeout} {
			if errors.Is(err, kind) {
				return nil, kind
			}
		}
		return nil, ErrConnectFailed
	}
	defer client.Close()
	guard := newSessionGuard(ctx, client)
	defer guard.release()
	assets, err := discoverMenuSession(client)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return assets, err
}

func discoverMenuSession(client *Client) ([]types.JumpServerAsset, error) {
	s, err := client.NewSession()
	if err != nil {
		return nil, ErrSessionClosed
	}
	defer s.Close()
	if s.RequestPty(jumpServerPtyTerm, 1000, 300, ssh.TerminalModes{}) != nil {
		return nil, ErrSessionClosed
	}
	in, err := s.StdinPipe()
	if err != nil {
		return nil, ErrSessionClosed
	}
	out, err := s.StdoutPipe()
	if err != nil || s.Shell() != nil {
		return nil, ErrSessionClosed
	}
	return queryMenu(out, in)
}

// A complete prompt terminates each response. Never infer readiness from an idle socket.
func readMenu(r io.Reader, prompt *regexp.Regexp) (string, error) {
	var b strings.Builder
	buf := make([]byte, 16384)
	for b.Len() < 2<<20 {
		n, err := r.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			return "", ErrSessionClosed
		}
		raw := b.String()
		tail := raw[strings.LastIndexByte(raw, '\n')+1:]
		if len(tail) > 256 || !strings.Contains(tail, ">") {
			continue
		}

		if prompt.MatchString(strings.TrimLeft(menuCursor.ReplaceAllString(menuColor.ReplaceAllString(tail, ""), ""), "\r")) {
			return menuColor.ReplaceAllString(strings.ReplaceAll(strings.ReplaceAll(raw, "\r\r\n", "\n"), "\r\n", "\n"), ""), nil
		}
	}
	return "", ErrSessionClosed
}

type menuPaging struct {
	number, size, pages, total int
	next                       bool
}

func parseMenuPage(text string) ([]types.JumpServerAsset, menuPaging, error) {
	var stats menuPaging
	var rows []types.JumpServerAsset
	header := false
	pipeColumns := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.Trim(line, " ")
		if !header && strings.Contains(line, "ID") {
			line = strings.TrimLeft(menuCursor.ReplaceAllString(line, ""), " \r")
		}
		switch {
		case menuHeader.MatchString(line):
			if header || stats.number != 0 {
				return nil, stats, ErrSessionClosed
			}
			header = true
			pipeColumns = strings.Contains(line, "|")
		case menuRow.MatchString(line):
			if !header || stats.number != 0 || strings.IndexFunc(line, unicode.IsControl) >= 0 || strings.IndexFunc(line, func(r rune) bool { return r != ' ' && unicode.IsSpace(r) }) >= 0 {
				return nil, stats, ErrSessionClosed
			}
			fields := strings.Fields(line)
			if len(fields) < 3 {
				return nil, stats, ErrSessionClosed
			}
			if pipeColumns {
				if len(fields) < 5 || fields[1] != "|" || fields[3] != "|" || (len(fields) > 5 && fields[5] != "|") {
					return nil, stats, ErrSessionClosed
				}
				fields = []string{fields[0], fields[2], fields[4]}
			} else if len(fields) != 3 {
				return nil, stats, ErrSessionClosed
			}
			a := types.JumpServerAsset{Name: fields[1], IP: fields[2]}
			if !validMenuAsset(a) {
				return nil, stats, ErrSessionClosed
			}
			rows = append(rows, a)
		case menuStats.MatchString(line):
			if stats.number != 0 {
				return nil, stats, ErrSessionClosed
			}
			values := []*int{&stats.number, &stats.size, &stats.pages, &stats.total}
			for i, m := range menuStats.FindStringSubmatch(line)[1:] {
				v, e := strconv.Atoi(m)
				if e != nil || v > 100000 {
					return nil, stats, ErrSessionClosed
				}
				*values[i] = v
			}
			if stats.number == 0 || stats.size == 0 || stats.pages != (stats.total+stats.size-1)/stats.size || stats.number > stats.pages {
				return nil, stats, ErrSessionClosed
			}
		case stats.number != 0 && menuNext.MatchString(line):
			stats.next = true
		}
	}
	want := stats.size
	if stats.number == stats.pages {
		want = stats.total - (stats.number-1)*stats.size
	}
	if !header || stats.number == 0 || len(rows) != want {
		return nil, stats, ErrSessionClosed
	}
	return rows, stats, nil
}

func queryMenu(out io.Reader, in io.Writer) ([]types.JumpServerAsset, error) {
	m, err := readMenu(out, menuPrompt)
	if err != nil || !strings.Contains(strings.ToLower(m), "jumpserver") || !menuList.MatchString(m) {
		return nil, ErrSessionClosed
	}
	var first menuPaging
	var assets []types.JumpServerAsset
	command := "p\r"
	for page := 1; ; page++ {
		if n, e := io.WriteString(in, command); e != nil || n != len(command) {
			return nil, ErrSessionClosed
		}
		text, e := readMenu(out, hostPrompt)
		if e != nil {
			return nil, e
		}
		rows, stats, e := parseMenuPage(text)
		if e != nil || stats.number != page {
			return nil, ErrSessionClosed
		}
		if page == 1 {
			first = stats
		} else if stats.size != first.size || stats.pages != first.pages || stats.total != first.total {
			return nil, ErrSessionClosed
		}
		assets = append(assets, rows...)
		if page == stats.pages {
			return assets, nil
		}
		// Only the navigation footer can authorize another menu write.
		if !stats.next {
			return nil, ErrSessionClosed
		}
		command = "n\r"
	}
}
