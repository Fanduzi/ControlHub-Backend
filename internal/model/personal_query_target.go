package model

// PersonalTargetPage is the discovery projection for a personally owned
// machine identity. It contains only choices needed by ordinary SQL Execute.
type PersonalTargetPage struct {
	Items    []PersonalQueryTarget `json:"items"`
	NextPage *int                  `json:"nextPage,omitempty"`
}

type PersonalQueryTarget struct {
	ResourceID  uint64                    `json:"resourceId"`
	DisplayName string                    `json:"displayName"`
	Engine      string                    `json:"engine"`
	Connections []PersonalQueryConnection `json:"connections,omitempty"`
}

type PersonalQueryConnection struct {
	Database      string `json:"database"`
	DefaultSchema string `json:"defaultSchema"`
}
