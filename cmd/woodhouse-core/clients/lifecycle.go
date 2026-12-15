package clients

import (
	"errors"

	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
)

// Lifecycle ends a client's access and removes it. The installer uses it on
// uninstall and to decide whether a client still needs an install token.
type Lifecycle struct {
	clientManager *core.ClientManager
	jwt           *JWTManager
	deviceManager *core.DeviceManager
}

// NewLifecycle returns a Lifecycle over the given managers.
func NewLifecycle(clientManager *core.ClientManager, jwt *JWTManager, deviceManager *core.DeviceManager) *Lifecycle {
	return &Lifecycle{clientManager: clientManager, jwt: jwt, deviceManager: deviceManager}
}

// IsPaired reports whether a paired client record exists for the id.
func (l *Lifecycle) IsPaired(clientID string) bool {
	c := l.clientManager.FindClient(clientID)
	return c != nil && c.Paired
}

// IsOnline reports whether the client is connected to core.
func (l *Lifecycle) IsOnline(clientID string) bool {
	c := l.clientManager.FindClient(clientID)
	return c != nil && c.Online
}

// Revoke unpairs the client and revokes its credentials, as the UI's unpair
// does. The record and its devices stay. An unknown client is not an error.
func (l *Lifecycle) Revoke(clientID string) error {
	err := l.clientManager.SetClientPaired(clientID, false)
	if err != nil && !errors.Is(err, core.ErrClientNotFound) {
		return err
	}
	l.jwt.RevokeClient(clientID)
	return nil
}

// RevokeAndDelete revokes the client's credentials, removes its devices and
// deletes the client record. An unknown client is not an error.
func (l *Lifecycle) RevokeAndDelete(clientID string) error {
	l.jwt.RevokeClient(clientID)

	var firstErr error
	for dev := range l.deviceManager.GetDevices() {
		if dev.GetClientId() != clientID {
			continue
		}
		if err := l.deviceManager.RemoveDevice(dev.GetId(), true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if err := l.clientManager.ForgetClient(clientID); err != nil && !errors.Is(err, core.ErrClientNotFound) && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
