package types

// JumpServerAsset contains only the identity columns exposed by the KoKo menu.
type JumpServerAsset struct {
	Name string `json:"name"`
	IP   string `json:"ip"`
}
