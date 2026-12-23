package spool

import (
	"os"
	"sync"
)

// Presence is a server's claim to be alive; closing it, or dying, gives it up.
type Presence struct {
	once sync.Once
	f    *os.File // nil where there is no flock
}

// Close gives the claim up. Further calls do nothing.
func (p *Presence) Close() error {
	var err error
	p.once.Do(func() {
		if p.f != nil {
			err = p.f.Close()
		}
	})
	return err
}
