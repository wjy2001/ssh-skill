package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"ssh-skill/internal/types"
)

// ===========================================================================
// U2 TDD tests (B6: SFTP defaults, atomic landing, size verification,
// stall detection, permanent-error policy and progress reporting).
//
// These tests are written before the U2 production implementation. They use
// the agreed U2 surface (TransferOptions, UploadWithOptions, DownloadWithOptions).
// An in-process SSH+SFTP server backed by an in-memory filesystem makes every
// failure mode deterministic without touching production code.
// ===========================================================================

func writeLocalFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write local file %s: %v", p, err)
	}
	return p
}

func readLocalFile(t *testing.T, p string) []byte {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read local file %s: %v", p, err)
	}
	return data
}

func localEntryNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

func makePayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func transferOptions(maxAttempts int) TransferOptions {
	return TransferOptions{
		Timeout: 10 * time.Second,
		Connect: ConnectOptions{
			ConnectTimeout: 3 * time.Second,
			Retry:          RetryConfig{MaxAttempts: maxAttempts, BaseDelay: 10 * time.Millisecond, MaxDelay: 20 * time.Millisecond},
		},
		SFTP: SFTPConfig{MaxConcurrent: 1},
	}
}

// transferWithGuard prevents a transport bug from hanging the whole package.
func transferWithGuard(t *testing.T, limit time.Duration, fn func() (*types.FileTransferResult, error)) (*types.FileTransferResult, error) {
	t.Helper()
	type outcome struct {
		res *types.FileTransferResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := fn()
		ch <- outcome{res: res, err: err}
	}()
	select {
	case out := <-ch:
		return out.res, out.err
	case <-time.After(limit):
		t.Fatalf("transfer did not return within %s", limit)
		return nil, nil
	}
}

// assertNoBackslashPaths verifies that no remote path received by the SFTP
// server used a Windows separator. Production code must build remote paths
// with POSIX path semantics even on Windows.
func assertNoBackslashPaths(t *testing.T, fs *memFS) {
	t.Helper()
	for _, p := range fs.RawPaths() {
		if strings.Contains(p, `\`) {
			t.Errorf("SFTP server received remote path %q containing a Windows separator; remote paths must stay POSIX", p)
		}
	}
}

// assertFSDirNames asserts the exact directory contents (sorted) so any
// leftover temporary file, regardless of its name, fails the test.
func assertFSDirNames(t *testing.T, fs *memFS, dir string, want ...string) {
	t.Helper()
	got := fs.listDir(dir)
	if len(got) != len(want) {
		t.Fatalf("remote %s entries = %v, want %v (no new/temporary files may remain)", dir, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("remote %s entries = %v, want %v", dir, got, want)
		}
	}
}

// ===========================================================================
// In-memory SFTP server
// ===========================================================================

// memFS is a tiny POSIX-path in-memory filesystem with fault injection knobs.
// Fault fields are read under mu by the handlers; tests configure them before
// starting a transfer.
type memFS struct {
	mu    sync.Mutex
	files map[string][]byte
	dirs  map[string]bool

	// failReadAfter: once a read starts at or beyond this offset, return a
	// non-EOF error. -1 disables.
	failReadAfter int64
	// stallReadAfter: once a read starts at or beyond this offset, block
	// until unblock is closed. -1 disables.
	stallReadAfter int64
	// failWriteAfter: once this many bytes were offered to a single file,
	// subsequent writes fail. -1 disables.
	failWriteAfter int64
	// dropWriteAfter: accept writes but persist only bytes below this offset
	// (silent short write). -1 disables.
	dropWriteAfter int64
	// disconnectAfterWrites: close the underlying SSH connection once this
	// many bytes were written on that connection. -1 disables.
	disconnectAfterWrites int64
	posixRenameErr        error
	renameErr             error
	renameCalls           []string
	// setup replaces normal subsystem startup in setup failure tests.
	setup func(*ssh.Request, <-chan *ssh.Request)
	// statSize overrides the reported size for a path (bypasses the real
	// in-memory length), simulating a size-verification mismatch.
	statSize map[string]int64

	// readDelay/writeDelay sleep on every read/write, making stage timings
	// measurable and spreading transfers past the 100ms progress throttle.
	readDelay  time.Duration
	writeDelay time.Duration
	// firstWriteDelay sleeps only on the first write of the whole FS.
	firstWriteDelay time.Duration
	firstWriteDone  bool

	// writeBytes counts bytes offered per path for write-fault thresholds.
	writeBytes map[string]int64

	// Remote paths exactly as received by the SFTP handlers. The raw value is
	// recorded so a Windows host separator leaking into a remote path is
	// caught even if the protocol layer would normally normalise it.
	rawPaths    []string
	uploadPaths []string

	// Observation counters for packet size and write concurrency.
	maxWriteLen       int
	inFlightWrites    int
	maxInFlightWrites int

	// unblock releases readers/writers blocked by stallReadAfter.
	unblock chan struct{}
}

func newMemFS() *memFS {
	return &memFS{
		files:                 make(map[string][]byte),
		dirs:                  map[string]bool{"/": true},
		failReadAfter:         -1,
		stallReadAfter:        -1,
		failWriteAfter:        -1,
		dropWriteAfter:        -1,
		disconnectAfterWrites: -1,
		statSize:              make(map[string]int64),
		writeBytes:            make(map[string]int64),
		unblock:               make(chan struct{}),
	}
}

// RawPaths returns a copy of every remote path received by the SFTP handlers.
func (fs *memFS) RawPaths() []string {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]string(nil), fs.rawPaths...)
}

// MaxWriteLen is the largest single WriteAt payload seen by the server.
func (fs *memFS) MaxWriteLen() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.maxWriteLen
}

// MaxInFlightWrites is the peak number of concurrent WriteAt calls.
func (fs *memFS) MaxInFlightWrites() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.maxInFlightWrites
}

func (fs *memFS) recordRaw(paths ...string) {
	fs.mu.Lock()
	fs.rawPaths = append(fs.rawPaths, paths...)
	fs.mu.Unlock()
}

func normPath(p string) string {
	if p == "" {
		return "/"
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return path.Clean(p)
}

func (fs *memFS) put(p string, data []byte) {
	p = normPath(p)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.files[p] = append([]byte(nil), data...)
	fs.ensureDirLocked(path.Dir(p))
}

func (fs *memFS) mkdirAll(p string) {
	p = normPath(p)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.ensureDirLocked(p)
}

func (fs *memFS) ensureDirLocked(p string) {
	p = normPath(p)
	fs.dirs[p] = true
	if p == "/" {
		return
	}
	parent := path.Dir(p)
	for parent != "/" && parent != "." {
		fs.dirs[parent] = true
		parent = path.Dir(parent)
	}
	fs.dirs["/"] = true
}

func (fs *memFS) content(p string) ([]byte, bool) {
	p = normPath(p)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	data, ok := fs.files[p]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), data...), true
}

func (fs *memFS) listDir(p string) []string {
	p = normPath(p)
	fs.mu.Lock()
	defer fs.mu.Unlock()
	var names []string
	for q := range fs.files {
		if path.Dir(q) == p {
			names = append(names, path.Base(q))
		}
	}
	for d := range fs.dirs {
		if d != p && path.Dir(d) == p {
			names = append(names, path.Base(d))
		}
	}
	sort.Strings(names)
	return names
}

type memFileInfo struct {
	name string
	size int64
	dir  bool
	mod  time.Time
}

func (i memFileInfo) Name() string       { return i.name }
func (i memFileInfo) Size() int64        { return i.size }
func (i memFileInfo) ModTime() time.Time { return i.mod }
func (i memFileInfo) IsDir() bool        { return i.dir }
func (i memFileInfo) Sys() interface{}   { return nil }

func (i memFileInfo) Mode() os.FileMode {
	if i.dir {
		return os.ModeDir | 0o755
	}
	return 0o644
}

type memLister []os.FileInfo

func (l memLister) ListAt(dst []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[off:])
	return n, nil
}

type memHandlers struct {
	fs *memFS

	// disconnect closes once the connection should be torn down mid-transfer.
	disconnect     chan struct{}
	disconnectOnce sync.Once
	written        int64 // bytes written on this connection, guarded by fs.mu
}

func newMemHandlers(fs *memFS) *memHandlers {
	return &memHandlers{fs: fs, disconnect: make(chan struct{})}
}

// trackWrite counts bytes on the current connection and requests a transport
// disconnect once the configured threshold is reached.
func (h *memHandlers) trackWrite(n int64) {
	h.fs.mu.Lock()
	h.written += n
	threshold := h.fs.disconnectAfterWrites
	reached := threshold >= 0 && h.written >= threshold
	h.fs.mu.Unlock()
	if reached {
		h.disconnectOnce.Do(func() { close(h.disconnect) })
	}
}

func (h *memHandlers) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	h.fs.recordRaw(r.Filepath)
	p := normPath(r.Filepath)
	h.fs.mu.Lock()
	data, ok := h.fs.files[p]
	h.fs.mu.Unlock()
	if !ok {
		return nil, &os.PathError{Op: "open", Path: p, Err: os.ErrNotExist}
	}
	return &memReaderAt{fs: h.fs, data: append([]byte(nil), data...)}, nil
}

func (h *memHandlers) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	h.fs.recordRaw(r.Filepath)
	p := normPath(r.Filepath)
	h.fs.mu.Lock()
	h.fs.uploadPaths = append(h.fs.uploadPaths, p)
	h.fs.files[p] = nil
	h.fs.writeBytes[p] = 0
	h.fs.ensureDirLocked(path.Dir(p))
	h.fs.mu.Unlock()
	return &memWriterAt{fs: h.fs, path: p, h: h}, nil
}

// OpenFile supports clients that open a file for read+write. The combined
// handle satisfies both io.ReaderAt and io.WriterAt.
func (h *memHandlers) OpenFile(r *sftp.Request) (sftp.WriterAtReaderAt, error) {
	h.fs.recordRaw(r.Filepath)
	p := normPath(r.Filepath)
	h.fs.mu.Lock()
	h.fs.uploadPaths = append(h.fs.uploadPaths, p)
	if _, ok := h.fs.files[p]; !ok || r.Pflags().Trunc {
		h.fs.files[p] = nil
		h.fs.writeBytes[p] = 0
	}
	h.fs.ensureDirLocked(path.Dir(p))
	h.fs.mu.Unlock()
	return &memFileRW{fs: h.fs, path: p, h: h}, nil
}

func (h *memHandlers) Filecmd(r *sftp.Request) error {
	h.fs.recordRaw(r.Filepath, r.Target)
	fs := h.fs
	switch r.Method {
	case "Mkdir":
		fs.mu.Lock()
		fs.ensureDirLocked(normPath(r.Filepath))
		fs.mu.Unlock()
		return nil
	case "Rmdir":
		fs.mu.Lock()
		delete(fs.dirs, normPath(r.Filepath))
		fs.mu.Unlock()
		return nil
	case "Rename", "PosixRename":
		from := normPath(r.Filepath)
		to := normPath(r.Target)
		fs.mu.Lock()
		defer fs.mu.Unlock()
		fs.renameCalls = append(fs.renameCalls, r.Method)
		if r.Method == "PosixRename" && fs.posixRenameErr != nil {
			return fs.posixRenameErr
		}
		if r.Method == "Rename" {
			if fs.renameErr != nil {
				return fs.renameErr
			}
			if _, exists := fs.files[to]; exists {
				return sftp.ErrSSHFxFailure
			}
		}
		data, ok := fs.files[from]
		if !ok {
			return &os.PathError{Op: "rename", Path: from, Err: os.ErrNotExist}
		}
		fs.files[to] = data
		delete(fs.files, from)
		fs.ensureDirLocked(path.Dir(to))
		return nil
	case "Remove":
		fs.mu.Lock()
		delete(fs.files, normPath(r.Filepath))
		fs.mu.Unlock()
		return nil
	case "Setstat", "Fsetstat", "StatVFS":
		// Size/attrib changes are not modelled: tests only care that the
		// server accepts the request rather than reporting "unsupported".
		return nil
	default:
		return nil
	}
}

// Implement sftp.PosixRenameFileCmder so the request server keeps the extension
// distinct from a standard Rename request instead of translating it to Rename.
func (h *memHandlers) PosixRename(r *sftp.Request) error { return h.Filecmd(r) }

func (h *memHandlers) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	h.fs.recordRaw(r.Filepath)
	fs := h.fs
	p := normPath(r.Filepath)

	fs.mu.Lock()
	defer fs.mu.Unlock()

	switch r.Method {
	case "Stat", "Lstat":
		if data, ok := fs.files[p]; ok {
			size := int64(len(data))
			if override, ok := fs.statSize[p]; ok {
				size = override
			}
			return memLister{memFileInfo{name: path.Base(p), size: size, mod: time.Now()}}, nil
		}
		if fs.dirs[p] {
			return memLister{memFileInfo{name: path.Base(p), dir: true, mod: time.Now()}}, nil
		}
		return nil, &os.PathError{Op: "stat", Path: p, Err: os.ErrNotExist}
	case "List":
		var infos []os.FileInfo
		for q, data := range fs.files {
			if path.Dir(q) == p {
				infos = append(infos, memFileInfo{name: path.Base(q), size: int64(len(data)), mod: time.Now()})
			}
		}
		for d := range fs.dirs {
			if d != p && path.Dir(d) == p {
				infos = append(infos, memFileInfo{name: path.Base(d), dir: true, mod: time.Now()})
			}
		}
		return memLister(infos), nil
	}
	return nil, &os.PathError{Op: "list", Path: p, Err: os.ErrNotExist}
}

func (h *memHandlers) Lstat(r *sftp.Request) (sftp.ListerAt, error) { return h.Filelist(r) }

func (h *memHandlers) RealPath(p string) string { return normPath(p) }

func (h *memHandlers) LookupUserName(u string) string  { return u }
func (h *memHandlers) LookupGroupName(g string) string { return g }

type memReaderAt struct {
	fs   *memFS
	data []byte
}

func (r *memReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.fs.mu.Lock()
	failAfter := r.fs.failReadAfter
	stallAfter := r.fs.stallReadAfter
	delay := r.fs.readDelay
	unblock := r.fs.unblock
	r.fs.mu.Unlock()

	if stallAfter >= 0 && off >= stallAfter {
		<-unblock
		return 0, io.ErrUnexpectedEOF
	}
	if failAfter >= 0 && off >= failAfter {
		return 0, io.ErrUnexpectedEOF
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	if delay > 0 {
		time.Sleep(delay)
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type memWriterAt struct {
	fs   *memFS
	path string
	h    *memHandlers
}

func (w *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	fs := w.fs

	fs.mu.Lock()
	failAfter := fs.failWriteAfter
	dropAfter := fs.dropWriteAfter
	prior := fs.writeBytes[w.path]
	fs.writeBytes[w.path] = prior + int64(len(p))
	if len(p) > fs.maxWriteLen {
		fs.maxWriteLen = len(p)
	}
	delay := fs.writeDelay
	if fs.firstWriteDelay > 0 && !fs.firstWriteDone {
		fs.firstWriteDone = true
		delay = fs.firstWriteDelay
	}
	fs.inFlightWrites++
	if fs.inFlightWrites > fs.maxInFlightWrites {
		fs.maxInFlightWrites = fs.inFlightWrites
	}
	fs.mu.Unlock()

	defer func() {
		fs.mu.Lock()
		fs.inFlightWrites--
		fs.mu.Unlock()
	}()

	if delay > 0 {
		time.Sleep(delay)
	}

	if failAfter >= 0 && prior >= failAfter {
		return 0, fmt.Errorf("injected write failure at offset %d", off)
	}

	toStore := p
	if dropAfter >= 0 {
		if off >= dropAfter {
			toStore = nil
		} else if off+int64(len(toStore)) > dropAfter {
			toStore = toStore[:dropAfter-off]
		}
	}

	if len(toStore) > 0 {
		fs.mu.Lock()
		cur := fs.files[w.path]
		end := off + int64(len(toStore))
		if int64(len(cur)) < end {
			grown := make([]byte, end)
			copy(grown, cur)
			cur = grown
		}
		copy(cur[off:], toStore)
		fs.files[w.path] = cur
		fs.mu.Unlock()
	}
	if w.h != nil {
		w.h.trackWrite(int64(len(p)))
	}
	return len(p), nil
}

type memFileRW struct {
	fs   *memFS
	path string
	h    *memHandlers
}

func (f *memFileRW) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	data := append([]byte(nil), f.fs.files[f.path]...)
	f.fs.mu.Unlock()
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(p, data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memFileRW) WriteAt(p []byte, off int64) (int, error) {
	return (&memWriterAt{fs: f.fs, path: f.path, h: f.h}).WriteAt(p, off)
}

// sftpTestServer is an in-process SSH server that speaks the SFTP subsystem
// over the in-memory handlers above.
type sftpTestServer struct {
	Addr string

	listener net.Listener
	accepts  int32
	stopOnce sync.Once

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

func startSFTPTestServer(t *testing.T, fs *memFS) *sftpTestServer {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("generate ed25519 host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}

	serverCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "testuser" && string(pass) == "testpass" {
				return nil, nil
			}
			return nil, fmt.Errorf("password rejected for %q", c.User())
		},
	}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	s := &sftpTestServer{
		Addr:     ln.Addr().String(),
		listener: ln,
		conns:    make(map[net.Conn]struct{}),
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			atomic.AddInt32(&s.accepts, 1)
			s.mu.Lock()
			s.conns[conn] = struct{}{}
			s.mu.Unlock()
			go s.handleConn(conn, serverCfg, fs)
		}
	}()
	t.Cleanup(s.stop)
	return s
}

func (s *sftpTestServer) AcceptCount() int { return int(atomic.LoadInt32(&s.accepts)) }

func (s *sftpTestServer) stop() {
	s.stopOnce.Do(func() {
		_ = s.listener.Close()
		s.mu.Lock()
		for conn := range s.conns {
			_ = conn.Close()
		}
		s.mu.Unlock()
	})
}

func (s *sftpTestServer) handleConn(conn net.Conn, cfg *ssh.ServerConfig, fs *memFS) {
	handlers := newMemHandlers(fs)
	done := make(chan struct{})
	go func() {
		select {
		case <-handlers.disconnect:
			// Simulate a real transport failure mid-transfer: close the
			// underlying SSH connection so the client sees EOF/reset, which
			// is a retryable error.
			_ = conn.Close()
		case <-done:
		}
	}()

	defer func() {
		close(done)
		_ = conn.Close()
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go serveSFTPSession(ch, chReqs, handlers)
	}
}

func serveSFTPSession(ch ssh.Channel, reqs <-chan *ssh.Request, handlers *memHandlers) {
	defer ch.Close()
	for req := range reqs {
		if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
			if setup := handlers.fs.setup; setup != nil {
				setup(req, reqs)
				return
			}
			_ = req.Reply(true, nil)
			srv := sftp.NewRequestServer(ch, sftp.Handlers{
				FileGet:  handlers,
				FilePut:  handlers,
				FileCmd:  handlers,
				FileList: handlers,
			})
			_ = srv.Serve()
			return
		}
		if req.WantReply {
			_ = req.Reply(false, nil)
		}
	}
}

// ===========================================================================
// B6 tests
// ===========================================================================

// TestSFTPDefaultAndConfigurableOptions is B6: default options must converge
// on 32KB packets and must not trip a short stall timeout; explicit packet-size
// knobs must be visible on the wire.
func TestSFTPDefaultAndConfigurableOptions(t *testing.T) {
	t.Run("default options use 32KB packets", func(t *testing.T) {
		payload := makePayload(256 * 1024) // > 128KB so concurrent writes engage
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		srv := startSFTPTestServer(t, fs)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		local := writeLocalFile(t, t.TempDir(), "big.bin", payload)
		// Zero value: all SFTP knobs must fall back to their defaults.
		res, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/big.bin", TransferOptions{}, nil)
		})
		if err != nil {
			t.Fatalf("UploadWithOptions with default options: %v", err)
		}
		if res.SizeBytes != int64(len(payload)) {
			t.Errorf("upload SizeBytes = %d, want %d", res.SizeBytes, len(payload))
		}
		if got, ok := fs.content("/transfer/big.bin"); !ok || !bytes.Equal(got, payload) {
			t.Fatalf("remote content mismatch after upload (ok=%v, len=%d)", ok, len(got))
		}
		// The current buggy default is 64KB; the contract is 32KB.
		if got := fs.MaxWriteLen(); got <= 0 || got > 32768 {
			t.Fatalf("max server-side WriteAt chunk = %d, want 1..32768 (default packet size must be 32KB)", got)
		}

		downloadDir := t.TempDir()
		dst := filepath.Join(downloadDir, "big.bin")
		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/big.bin", dst, TransferOptions{}, nil)
		}); err != nil {
			t.Fatalf("DownloadWithOptions with default options: %v", err)
		}
		if got := readLocalFile(t, dst); !bytes.Equal(got, payload) {
			t.Fatalf("downloaded content mismatch: len=%d want=%d", len(got), len(payload))
		}
		assertNoBackslashPaths(t, fs)
	})

	t.Run("explicit packet size reaches the wire", func(t *testing.T) {
		payload := makePayload(256 * 1024)
		cases := []struct {
			name          string
			cfg           SFTPConfig
			wantMax       int
			wantAbove32Ki bool
		}{
			{"16KB", SFTPConfig{PacketSize: 16384, MaxConcurrent: 4}, 16384, false},
			{"64KB", SFTPConfig{PacketSize: 65536, MaxConcurrent: 4}, 0, true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fs := newMemFS()
				fs.mkdirAll("/transfer")
				srv := startSFTPTestServer(t, fs)
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()

				local := writeLocalFile(t, t.TempDir(), "big.bin", payload)
				opts := TransferOptions{
					Timeout: 10 * time.Second,
					Connect: ConnectOptions{ConnectTimeout: 3 * time.Second, Retry: RetryConfig{MaxAttempts: 1}},
					SFTP:    tc.cfg,
				}
				if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
					return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/big.bin", opts, nil)
				}); err != nil {
					t.Fatalf("UploadWithOptions: %v", err)
				}
				if got, ok := fs.content("/transfer/big.bin"); !ok || !bytes.Equal(got, payload) {
					t.Fatalf("remote content mismatch after upload (ok=%v, len=%d)", ok, len(got))
				}
				got := fs.MaxWriteLen()
				if tc.wantAbove32Ki {
					if got <= 32768 {
						t.Fatalf("max server-side WriteAt chunk = %d, want > 32768 for PacketSize=65536", got)
					}
				} else if got <= 0 || got > tc.wantMax {
					t.Fatalf("max server-side WriteAt chunk = %d, want 1..%d for PacketSize=%d", got, tc.wantMax, tc.cfg.PacketSize)
				}
				if got := fs.MaxInFlightWrites(); got < 1 {
					t.Fatalf("max in-flight writes = %d, want >= 1", got)
				}
				assertNoBackslashPaths(t, fs)
			})
		}
	})

	t.Run("zero StallTimeout uses the long default", func(t *testing.T) {
		// A 250ms no-progress gap must not trip the default stall timeout
		// (the documented default is tens of seconds, not a short value).
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		fs.firstWriteDelay = 250 * time.Millisecond
		srv := startSFTPTestServer(t, fs)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		payload := makePayload(64 * 1024)
		local := writeLocalFile(t, t.TempDir(), "slow.bin", payload)
		opts := TransferOptions{SFTP: SFTPConfig{MaxConcurrent: 1}} // StallTimeout left zero
		res, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/slow.bin", opts, nil)
		})
		if err != nil {
			t.Fatalf("StallTimeout 0 must fall back to a long default, not a short timeout: %v", err)
		}
		if res.SizeBytes != int64(len(payload)) {
			t.Errorf("upload SizeBytes = %d, want %d", res.SizeBytes, len(payload))
		}
		if got, ok := fs.content("/transfer/slow.bin"); !ok || !bytes.Equal(got, payload) {
			t.Fatalf("remote content mismatch after upload (ok=%v, len=%d)", ok, len(got))
		}
		assertNoBackslashPaths(t, fs)
	})
}

// TestSFTPAtomicLandingAndCleanup is B6: a failed transfer must never clobber
// the existing destination, must clean its temp file, and a success must
// atomically replace the destination. Remote paths are POSIX absolute paths so
// directory extraction must not use the host separator.
func TestSFTPAtomicLandingAndCleanup(t *testing.T) {
	payload := makePayload(128 * 1024)

	t.Run("download failure preserves target and cleans temp", func(t *testing.T) {
		fs := newMemFS()
		fs.put("/transfer/out.bin", payload)
		fs.failReadAfter = 8 * 1024
		srv := startSFTPTestServer(t, fs)

		dir := t.TempDir()
		target := writeLocalFile(t, dir, "out.bin", []byte("old-data"))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		opts := transferOptions(1)
		opts.SFTP.MaxConcurrent = 1

		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/out.bin", target, opts, nil)
		}); err == nil {
			t.Fatal("expected the interrupted download to fail")
		}
		if got := string(readLocalFile(t, target)); got != "old-data" {
			t.Fatalf("target content = %q, want old-data (a failed transfer must not overwrite the destination)", got)
		}
		if names := localEntryNames(t, dir); len(names) != 1 || names[0] != "out.bin" {
			t.Fatalf("local dir entries = %v, want [out.bin] (temporary file must be removed)", names)
		}
		assertNoBackslashPaths(t, fs)
	})

	t.Run("download success atomically replaces target", func(t *testing.T) {
		fs := newMemFS()
		fs.put("/transfer/out.bin", payload)
		srv := startSFTPTestServer(t, fs)

		dir := t.TempDir()
		target := writeLocalFile(t, dir, "out.bin", []byte("old-data"))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/out.bin", target, transferOptions(1), nil)
		}); err != nil {
			t.Fatalf("DownloadWithOptions: %v", err)
		}
		if got := readLocalFile(t, target); !bytes.Equal(got, payload) {
			t.Fatalf("downloaded content mismatch: len=%d want=%d", len(got), len(payload))
		}
		if names := localEntryNames(t, dir); len(names) != 1 || names[0] != "out.bin" {
			t.Fatalf("local dir entries = %v, want [out.bin]", names)
		}
		assertNoBackslashPaths(t, fs)
	})

	t.Run("upload failure preserves remote target and cleans temp", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		fs.put("/transfer/out.bin", []byte("remote-old"))
		fs.failWriteAfter = 8 * 1024
		srv := startSFTPTestServer(t, fs)

		local := writeLocalFile(t, t.TempDir(), "out.bin", payload)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", transferOptions(1), nil)
		}); err == nil {
			t.Fatal("expected the interrupted upload to fail")
		}
		if got, ok := fs.content("/transfer/out.bin"); !ok || string(got) != "remote-old" {
			t.Fatalf("remote target = %q (ok=%v), want remote-old (a failed transfer must not overwrite it)", got, ok)
		}
		assertFSDirNames(t, fs, "/transfer", "out.bin")
		assertNoBackslashPaths(t, fs)
	})

	t.Run("upload success replaces remote target over POSIX path", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		fs.put("/transfer/out.bin", []byte("remote-old"))
		srv := startSFTPTestServer(t, fs)

		local := writeLocalFile(t, t.TempDir(), "out.bin", payload)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", transferOptions(1), nil)
		}); err != nil {
			t.Fatalf("UploadWithOptions: %v", err)
		}
		if got, ok := fs.content("/transfer/out.bin"); !ok || !bytes.Equal(got, payload) {
			t.Fatalf("remote content mismatch after upload (ok=%v, len=%d)", ok, len(got))
		}
		assertFSDirNames(t, fs, "/transfer", "out.bin")
		// A wrong directory extraction must not leave anything in the remote
		// root either (the seeded directory is the only expected entry).
		assertFSDirNames(t, fs, "/", "transfer")
		assertNoBackslashPaths(t, fs)
	})
}

func TestSFTPUploadRenameFallback(t *testing.T) {
	for _, tc := range []struct {
		name      string
		posixErr  error
		renameErr error
		wantErr   error
		calls     string
	}{
		{"POSIX permission denied does not fall back", sftp.ErrSSHFxPermissionDenied, nil, os.ErrPermission, "PosixRename"},
		{"unsupported extension falls back", sftp.ErrSSHFxOpUnsupported, nil, nil, "PosixRename Rename"},
		{"denied fallback preserves target", sftp.ErrSSHFxOpUnsupported, sftp.ErrSSHFxPermissionDenied, os.ErrPermission, "PosixRename Rename"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newMemFS()
			fs.posixRenameErr, fs.renameErr = tc.posixErr, tc.renameErr
			wantContent := "new-data"
			if tc.wantErr != nil {
				wantContent = "old-data"
				fs.put("/transfer/out.bin", []byte(wantContent))
			}
			srv := startSFTPTestServer(t, fs)
			local := writeLocalFile(t, t.TempDir(), "out.bin", []byte("new-data"))
			_, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
				return UploadWithOptions(context.Background(), execConfig(srv.Addr), local, "/transfer/out.bin", transferOptions(1), nil)
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("upload error = %v, want %v", err, tc.wantErr)
			}
			fs.mu.Lock()
			calls := strings.Join(fs.renameCalls, " ")
			fs.mu.Unlock()
			if calls != tc.calls {
				t.Fatalf("rename calls = %q, want %q", calls, tc.calls)
			}
			if got, ok := fs.content("/transfer/out.bin"); !ok || string(got) != wantContent {
				t.Fatalf("remote target = %q (exists=%v), want %q", got, ok, wantContent)
			}
			assertFSDirNames(t, fs, "/transfer", "out.bin")
		})
	}
}

// TestSFTPSizeVerificationMismatch is B6: when the byte count does not match
// the expected size, the transfer fails, the destination is untouched and the
// temporary file is removed.
func TestSFTPSizeVerificationMismatch(t *testing.T) {
	t.Run("download reports short content", func(t *testing.T) {
		actual := makePayload(64 * 1024)
		fs := newMemFS()
		fs.put("/transfer/out.bin", actual)
		fs.statSize["/transfer/out.bin"] = int64(len(actual)) * 2
		srv := startSFTPTestServer(t, fs)

		dir := t.TempDir()
		target := writeLocalFile(t, dir, "out.bin", []byte("old-data"))

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		opts := transferOptions(1)
		opts.SFTP.MaxConcurrent = 1

		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/out.bin", target, opts, nil)
		}); err == nil {
			t.Fatal("expected size verification to fail when fewer bytes than Stat reports were received")
		}
		if got := string(readLocalFile(t, target)); got != "old-data" {
			t.Fatalf("target content = %q, want old-data", got)
		}
		if names := localEntryNames(t, dir); len(names) != 1 || names[0] != "out.bin" {
			t.Fatalf("local dir entries = %v, want [out.bin]", names)
		}
		assertNoBackslashPaths(t, fs)
	})

	t.Run("upload silently short remote write", func(t *testing.T) {
		payload := makePayload(64 * 1024)
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		fs.put("/transfer/out.bin", []byte("remote-old"))
		fs.dropWriteAfter = 16 * 1024
		srv := startSFTPTestServer(t, fs)

		local := writeLocalFile(t, t.TempDir(), "out.bin", payload)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		if _, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", transferOptions(1), nil)
		}); err == nil {
			t.Fatal("expected size verification to fail when the remote file is shorter than the local source")
		}
		if got, ok := fs.content("/transfer/out.bin"); !ok || string(got) != "remote-old" {
			t.Fatalf("remote target = %q (ok=%v), want remote-old", got, ok)
		}
		assertFSDirNames(t, fs, "/transfer", "out.bin")
		assertNoBackslashPaths(t, fs)
	})
}

// TestSFTPStallTimeout is B6: a transfer that stops making progress must abort
// with ErrTransferStall, leave the destination alone and clean the temp file.
func TestSFTPStallTimeout(t *testing.T) {
	fs := newMemFS()
	fs.put("/transfer/out.bin", makePayload(128*1024))
	fs.stallReadAfter = 8 * 1024
	defer close(fs.unblock)

	srv := startSFTPTestServer(t, fs)
	dir := t.TempDir()
	target := writeLocalFile(t, dir, "out.bin", []byte("old-data"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	opts := transferOptions(1)
	opts.Timeout = 5 * time.Second
	opts.SFTP = SFTPConfig{MaxConcurrent: 1, StallTimeout: 120 * time.Millisecond}

	started := time.Now()
	_, err := transferWithGuard(t, 3*time.Second, func() (*types.FileTransferResult, error) {
		return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/out.bin", target, opts, nil)
	})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("expected a stalled transfer to fail")
	}
	if !errors.Is(err, ErrTransferStall) {
		t.Fatalf("error = %v, want errors.Is(err, ErrTransferStall)", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 800*time.Millisecond {
		t.Fatalf("stalled transfer aborted after %s, want 100..800ms (StallTimeout 120ms)", elapsed)
	}
	if got := string(readLocalFile(t, target)); got != "old-data" {
		t.Fatalf("target content = %q, want old-data", got)
	}
	if names := localEntryNames(t, dir); len(names) != 1 || names[0] != "out.bin" {
		t.Fatalf("local dir entries = %v, want [out.bin] (temporary file must be removed)", names)
	}
	assertNoBackslashPaths(t, fs)
}

// TestSFTPPermanentErrorNoRetry is B6: permanent failures must not be retried
// and must not print a bogus "attempt 3/3" message. Missing remote/local paths
// classify as ErrKindConfigInvalid; a local directory must at least be
// non-retryable.
func TestSFTPPermanentErrorNoRetry(t *testing.T) {
	slowRetry := func() TransferOptions {
		return TransferOptions{
			Timeout: 5 * time.Second,
			Connect: ConnectOptions{
				ConnectTimeout: 2 * time.Second,
				Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: time.Second, MaxDelay: time.Second},
			},
			SFTP: SFTPConfig{MaxConcurrent: 1},
		}
	}

	t.Run("download remote file missing", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		srv := startSFTPTestServer(t, fs)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		started := time.Now()
		_, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/missing.bin", filepath.Join(t.TempDir(), "missing.bin"), slowRetry(), nil)
		})
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("expected a permanent error for a missing remote file")
		}
		if kind, _ := ClassifyError(err); kind != types.ErrKindConfigInvalid {
			t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindConfigInvalid)
		}
		if srv.AcceptCount() > 1 {
			t.Fatalf("server accepted %d connections, want at most 1 (permanent errors must not retry)", srv.AcceptCount())
		}
		if elapsed >= 700*time.Millisecond {
			t.Fatalf("returned after %s; a retry would wait BaseDelay=1s, so this indicates a permanent error was retried", elapsed)
		}
		if strings.Contains(err.Error(), "attempt 3/3") {
			t.Fatalf("error %q reports a retry that never happened", err)
		}
	})

	t.Run("upload local file missing", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		srv := startSFTPTestServer(t, fs)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		missing := filepath.Join(t.TempDir(), "does-not-exist.bin")
		started := time.Now()
		_, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), missing, "/transfer/out.bin", slowRetry(), nil)
		})
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("expected a permanent error for a missing local file")
		}
		if kind, _ := ClassifyError(err); kind != types.ErrKindConfigInvalid {
			t.Fatalf("ClassifyError(%v) kind = %q, want %q", err, kind, types.ErrKindConfigInvalid)
		}
		if srv.AcceptCount() > 1 {
			t.Fatalf("server accepted %d connections, want at most 1 (permanent errors must not retry)", srv.AcceptCount())
		}
		if elapsed >= 700*time.Millisecond {
			t.Fatalf("returned after %s; a retry would wait BaseDelay=1s", elapsed)
		}
		if strings.Contains(err.Error(), "attempt 3/3") {
			t.Fatalf("error %q reports a retry that never happened", err)
		}
	})

	t.Run("upload local path is a directory", func(t *testing.T) {
		fs := newMemFS()
		fs.mkdirAll("/transfer")
		srv := startSFTPTestServer(t, fs)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		started := time.Now()
		_, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), t.TempDir(), "/transfer/out.bin", slowRetry(), nil)
		})
		elapsed := time.Since(started)
		if err == nil {
			t.Fatal("expected a permanent error when the local path is a directory")
		}
		// A local directory cannot be uploaded; the failure must be treated as
		// permanent so the transfer is not attempted again.
		if IsRetryable(err) {
			t.Fatalf("IsRetryable(%v) = true, want false for a local directory", err)
		}
		if kind, retryable := ClassifyError(err); retryable {
			t.Fatalf("ClassifyError(%v) = (%q, true), want retryable=false", err, kind)
		}
		if srv.AcceptCount() > 1 {
			t.Fatalf("server accepted %d connections, want at most 1", srv.AcceptCount())
		}
		if elapsed >= 700*time.Millisecond {
			t.Fatalf("returned after %s; a retry would wait BaseDelay=1s", elapsed)
		}
		if strings.Contains(err.Error(), "attempt 3/3") {
			t.Fatalf("error %q reports a retry that never happened", err)
		}
	})
}

// TestSFTPUploadRetryUsesDeterministicTemp is B6: every attempt rewrites the
// same temporary sibling path, so retries interrupted by a dead connection do
// not accumulate one orphan per attempt, and the destination is never clobbered.
func TestSFTPUploadRetryUsesDeterministicTemp(t *testing.T) {
	fs := newMemFS()
	fs.put("/transfer/out.bin", []byte("remote-old"))
	// Tear the transport down after 8KB on every connection: each attempt
	// leaves a partial temp file that its doomed connection cannot remove.
	fs.disconnectAfterWrites = 8 * 1024
	srv := startSFTPTestServer(t, fs)

	payload := makePayload(256 * 1024)
	local := writeLocalFile(t, t.TempDir(), "out.bin", payload)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	res, err := transferWithGuard(t, 10*time.Second, func() (*types.FileTransferResult, error) {
		return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", transferOptions(2), nil)
	})
	if err == nil || !strings.HasPrefix(err.Error(), "upload attempt 2/2: ") {
		t.Fatalf("upload error = %v, want a disconnect on attempt 2/2", err)
	}
	if res == nil || res.Diagnostics == nil {
		t.Fatal("UploadWithOptions must return diagnostics on failure")
	}
	if diag := res.Diagnostics; diag.RetryCount != 1 || diag.Stage != "transfer" || diag.ErrorKind != types.ErrKindNetworkDisconnected {
		t.Fatalf("diagnostics = %+v, want one retry and a transport disconnect during transfer", diag)
	}
	if got := srv.AcceptCount(); got != 2 {
		t.Fatalf("accepted %d connections, want 2", got)
	}
	fs.mu.Lock()
	opened := append([]string(nil), fs.uploadPaths...)
	fs.mu.Unlock()
	tempPath := "/transfer/out.bin" + remoteTempSuffix
	if len(opened) != 2 || opened[0] != tempPath || opened[1] != tempPath {
		t.Fatalf("upload paths = %v, want both attempts to open %s", opened, tempPath)
	}

	// The deterministic temp path is reused by every attempt: at most one
	// leftover may remain, never one orphan per retry.
	names := fs.listDir("/transfer")
	if len(names) > 2 {
		t.Fatalf("remote /transfer entries = %v, want at most out.bin plus one shared temp file", names)
	}
	if got, ok := fs.content("/transfer/out.bin"); !ok || string(got) != "remote-old" {
		t.Fatalf("remote target = %q (ok=%v), want remote-old (failed attempts must never clobber the destination)", got, ok)
	}
	assertNoBackslashPaths(t, fs)
}

// TestTransferRetryCapsTotalDialAttempts guards against nested retries: the
// transfer loop is the only retry budget, so three attempts must open at most
// three connections (previously 3 connect retries inside each of 3 attempts).
func TestTransferRetryCapsTotalDialAttempts(t *testing.T) {
	srv := startConfigurableSSHServer(t, testSSHServerOpts{failFirst: 100})
	local := writeLocalFile(t, t.TempDir(), "out.bin", []byte("payload"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	opts := TransferOptions{
		Timeout: 5 * time.Second,
		Connect: ConnectOptions{
			ConnectTimeout: time.Second,
			Retry:          RetryConfig{MaxAttempts: 3, BaseDelay: 10 * time.Millisecond, MaxDelay: 20 * time.Millisecond},
		},
	}
	res, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
		return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", opts, nil)
	})
	if err == nil {
		t.Fatal("expected the transfer to fail while every handshake is dropped")
	}
	if res == nil || res.Diagnostics == nil || res.Diagnostics.RetryCount != 2 {
		t.Fatalf("result = %+v, want RetryCount 2", res)
	}
	if got := srv.AcceptCount(); got != 3 {
		t.Fatalf("server accepted %d connections, want exactly 3 (no nested connect retries)", got)
	}
}

func TestTransferSFTPSetupFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		wantErr  string
		wantKind types.ErrorKind
	}{
		{"subsystem rejected", false, "start sftp: ssh: subsystem request failed", types.ErrKindUnknown},
		{"parent canceled during setup", true, "context canceled", types.ErrKindCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fs := newMemFS()
			closed := make(chan struct{}, 1)
			fs.setup = func(req *ssh.Request, reqs <-chan *ssh.Request) {
				if tc.cancel {
					cancel()
				} else {
					_ = req.Reply(false, nil)
				}
				// The subsystem handler stays open until the client closes it.
				for range reqs {
				}
				select {
				case closed <- struct{}{}:
				default:
				}
			}
			srv := startSFTPTestServer(t, fs)
			local := filepath.Join(t.TempDir(), "out.bin")
			res, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
				return DownloadWithOptions(ctx, execConfig(srv.Addr), "/transfer/out.bin", local, transferOptions(3), nil)
			})
			want := "download attempt 1/3: " + tc.wantErr
			if err == nil || err.Error() != want || (tc.cancel && !errors.Is(err, context.Canceled)) {
				t.Fatalf("setup error = %v, want %q", err, want)
			}
			if res == nil || res.Diagnostics == nil {
				t.Fatal("download must return diagnostics even when setup fails")
			}
			diag := res.Diagnostics
			if diag.Stage != "transfer" || diag.Timings.SessionMs != 0 || diag.ErrorKind != tc.wantKind || diag.RetryCount != 0 {
				t.Fatalf("setup diagnostics = %+v, want transfer stage without a session or retry, kind %s", diag, tc.wantKind)
			}
			if got := srv.AcceptCount(); got != 1 {
				t.Fatalf("accepted %d connections, want 1", got)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("server did not observe subsystem closure")
			}
		})
	}
}

type retryWaitContext struct {
	context.Context
	firstDial    <-chan struct{}
	cancel       context.CancelFunc
	waiting      chan struct{}
	once         sync.Once
	checkedError int32
}

func (c *retryWaitContext) Err() error {
	select {
	case <-c.firstDial:
		// The retry policy checks Err after closing the failed connection and
		// cleaning up the per-connection timeout context.
		atomic.StoreInt32(&c.checkedError, 1)
	default:
	}
	return c.Context.Err()
}

func (c *retryWaitContext) Done() <-chan struct{} {
	if atomic.LoadInt32(&c.checkedError) != 0 {
		c.once.Do(func() {
			close(c.waiting)
			c.cancel()
		})
	}
	return c.Context.Done()
}

func TestTransferCanceledDuringRetryDelay(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepts int32
	firstDial := make(chan struct{})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			if atomic.AddInt32(&accepts, 1) == 1 {
				close(firstDial)
			}
			_ = conn.Close() // Drop the handshake, a retryable error.
		}
	}()
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := &retryWaitContext{Context: parent, firstDial: firstDial, cancel: cancel, waiting: make(chan struct{})}
	opts := transferOptions(3)
	opts.Timeout = 0 // The transfer uses the observable context directly.
	opts.Connect.Retry.BaseDelay = time.Minute
	local := writeLocalFile(t, t.TempDir(), "out.bin", []byte("payload"))
	res, err := transferWithGuard(t, 5*time.Second, func() (*types.FileTransferResult, error) {
		return UploadWithOptions(ctx, execConfig(ln.Addr().String()), local, "/transfer/out.bin", opts, nil)
	})
	select {
	case <-ctx.waiting:
	default:
		t.Fatal("did not enter retry delay")
	}
	// Cancellation in the wait is reported against the next scheduled attempt,
	// even though a second dial has not started.
	if !errors.Is(err, context.Canceled) || err.Error() != "upload attempt 2/3: context canceled" {
		t.Fatalf("backoff error = %v, want cancellation while waiting for attempt 2", err)
	}
	if res == nil || res.Diagnostics == nil {
		t.Fatal("upload must return diagnostics even when canceled")
	}
	diag := res.Diagnostics
	if diag.Stage != "connect" || diag.Timings.SessionMs != 0 || diag.ErrorKind != types.ErrKindCanceled || diag.RetryCount != 1 {
		t.Fatalf("backoff diagnostics = %+v, want canceled connect stage with no session and retry count 1", diag)
	}
	if got := atomic.LoadInt32(&accepts); got != 1 {
		t.Fatalf("accepted %d connections, want 1", got)
	}
}

// TestSFTPUploadStallAborts is B6: an upload that stops making progress must be
// aborted by the stall watchdog with ErrTransferStall, leaving the destination
// untouched.
func TestSFTPUploadStallAborts(t *testing.T) {
	fs := newMemFS()
	fs.mkdirAll("/transfer")
	fs.put("/transfer/out.bin", []byte("remote-old"))
	// The first write blocks far longer than the 120ms stall budget, so no
	// progress mark can be recorded while it hangs.
	fs.firstWriteDelay = 500 * time.Millisecond
	srv := startSFTPTestServer(t, fs)

	local := writeLocalFile(t, t.TempDir(), "out.bin", makePayload(256*1024))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	opts := TransferOptions{
		Timeout: 5 * time.Second,
		Connect: ConnectOptions{ConnectTimeout: 2 * time.Second, Retry: RetryConfig{MaxAttempts: 1}},
		SFTP:    SFTPConfig{MaxConcurrent: 1, StallTimeout: 120 * time.Millisecond},
	}

	started := time.Now()
	_, err := transferWithGuard(t, 3*time.Second, func() (*types.FileTransferResult, error) {
		return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/out.bin", opts, nil)
	})
	elapsed := time.Since(started)

	if err == nil {
		t.Fatal("expected a stalled upload to fail")
	}
	if !errors.Is(err, ErrTransferStall) {
		t.Fatalf("error = %v, want errors.Is(err, ErrTransferStall)", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("stalled upload aborted after %s, want 100ms..2s (StallTimeout 120ms)", elapsed)
	}
	if got, ok := fs.content("/transfer/out.bin"); !ok || string(got) != "remote-old" {
		t.Fatalf("remote target = %q (ok=%v), want remote-old (a stalled upload must not clobber it)", got, ok)
	}
	assertNoBackslashPaths(t, fs)
}

// TestSFTPProgressSingleFinalTick checks that the 100% tick is emitted once,
// after intermediate callbacks.
func TestSFTPProgressSingleFinalTick(t *testing.T) {
	type tick struct {
		bytes int64
		total int64
	}

	t.Run("success emits one final tick", func(t *testing.T) {
		var mu sync.Mutex
		var ticks []tick
		record := func(done, total int64, elapsed time.Duration) {
			mu.Lock()
			ticks = append(ticks, tick{bytes: done, total: total})
			mu.Unlock()
		}

		fs := newMemFS()
		fs.mkdirAll("/transfer")
		// 1MB with a 20ms server-side write delay keeps the transfer well over
		// the 100ms progress throttle, so mid-transfer ticks are emitted too.
		fs.writeDelay = 20 * time.Millisecond
		srv := startSFTPTestServer(t, fs)
		payload := makePayload(1024 * 1024)
		local := writeLocalFile(t, t.TempDir(), "big.bin", payload)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		opts := TransferOptions{
			Timeout: 10 * time.Second,
			Connect: ConnectOptions{ConnectTimeout: 3 * time.Second, Retry: RetryConfig{MaxAttempts: 1}},
			SFTP:    SFTPConfig{MaxConcurrent: 1},
		}
		if _, err := transferWithGuard(t, 10*time.Second, func() (*types.FileTransferResult, error) {
			return UploadWithOptions(ctx, execConfig(srv.Addr), local, "/transfer/big.bin", opts, record)
		}); err != nil {
			t.Fatalf("UploadWithOptions: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(ticks) == 0 {
			t.Fatal("no progress callbacks were emitted")
		}
		final := 0
		intermediate := 0
		for _, tk := range ticks {
			if tk.total > 0 && tk.bytes == tk.total {
				final++
			}
			if tk.total > 0 && tk.bytes > 0 && tk.bytes < tk.total {
				intermediate++
			}
		}
		if intermediate == 0 {
			t.Fatalf("expected at least one mid-transfer progress tick below 100%%; ticks=%v", ticks)
		}
		if final != 1 {
			t.Fatalf("100%% tick fired %d times, want exactly 1; ticks=%v", final, ticks)
		}
		last := ticks[len(ticks)-1]
		if last.total <= 0 || last.bytes != last.total {
			t.Fatalf("last progress callback = %+v, want it to be the single 100%% tick", last)
		}
		assertNoBackslashPaths(t, fs)
	})
}
