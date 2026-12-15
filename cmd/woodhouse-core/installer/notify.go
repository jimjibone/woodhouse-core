package installer

// NoticeLevel is how loudly a Notice is presented.
type NoticeLevel int

const (
	NoticeInfo NoticeLevel = iota + 1
	NoticeSuccess
	NoticeWarning
	NoticeError
)

// Notice is an admin notification from the installer.
type Notice struct {
	Level NoticeLevel
	Title string
	Body  string
	// CollapseKey makes a notice replace the previous one with the same key.
	CollapseKey string
	// Link is a client-relative path to the page the notice is about.
	Link string
}

// Notifier raises admin notifications. Notify must not block.
type Notifier interface {
	Notify(n Notice)
}

func (m *Manager) notify(n Notice) {
	if m.notifier != nil {
		m.notifier.Notify(n)
	}
}

// clientLink is the web UI page of an installed client.
func clientLink(id string) string { return "/settings/store/" + id }
