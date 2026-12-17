package link

// These are the only structured parts of rich messages exposed to Code Mode.
// None of the underlying message protobuf, encryption data or embedded media
// may be passed through.
type Details struct {
	Location  *Location     `json:"location,omitempty"`
	Contacts  []ContactCard `json:"contacts,omitempty"`
	Poll      *Poll         `json:"poll,omitempty"`
	Voice     bool          `json:"voiceNote,omitempty"`
	Seconds   uint32        `json:"durationSeconds,omitempty"`
	Forwarded bool          `json:"forwarded,omitempty"`
}
type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Name      string  `json:"name,omitempty"`
	Address   string  `json:"address,omitempty"`
}
type ContactCard struct {
	Name   string   `json:"name"`
	Phones []string `json:"phones"`
}
type Poll struct {
	Options   []string `json:"options"`
	Max       int      `json:"maxSelections"`
	Anonymous bool     `json:"anonymous"`
}
