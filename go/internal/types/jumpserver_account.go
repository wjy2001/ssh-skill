package types

// JumpServerAccount is a public projection of a permitted SSH system user.
type JumpServerAccount struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username"`
	Protocol string `json:"protocol"`
}
