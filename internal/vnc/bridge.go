// Package vnc carries graphical consoles: QEMU speaks the RFB protocol on a unix socket, and this
// moves those bytes to wherever a viewer is, without looking at them.
package vnc

import (
	"io"
	"sync"
)

// Bridge copies bytes both ways between a and b until either side ends, then closes both and
// returns once both copies have stopped.
func Bridge(a, b io.ReadWriteCloser) {
	var wg sync.WaitGroup
	var once sync.Once
	closeBoth := func() { a.Close(); b.Close() }
	copyOne := func(dst io.Writer, src io.Reader) {
		defer wg.Done()
		io.Copy(dst, src)
		once.Do(closeBoth) // one direction ended: the other cannot go on alone
	}
	wg.Add(2)
	go copyOne(a, b)
	go copyOne(b, a)
	wg.Wait()
}
