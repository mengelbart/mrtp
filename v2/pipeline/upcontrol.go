package pipeline

import (
	"sync"

	"github.com/mengelbart/mrtp/v2"
)

// UpControl passes control events on to the upstream of an element. Embedding
// it makes an element a [mrtp.Controllable] and a [mrtp.ControlLinker], so that
// events from its downstream reach the elements before it.
type UpControl struct {
	mu sync.Mutex
	up mrtp.Controllable
}

// LinkControl implements [mrtp.ControlLinker].
func (u *UpControl) LinkControl(up mrtp.Controllable) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.up = up
}

// Control implements [mrtp.Controllable]. It passes e on to the upstream.
func (u *UpControl) Control(e mrtp.ControlEvent) error {
	u.mu.Lock()
	up := u.up
	u.mu.Unlock()
	return controlUp(up, e)
}

var (
	_ mrtp.Controllable  = (*UpControl)(nil)
	_ mrtp.ControlLinker = (*UpControl)(nil)
)
