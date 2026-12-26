package agent

import (
	"errors"
	"fmt"
)

// ErrAgentGone means the agent's connection ended before the command's exit status.
var ErrAgentGone = errors.New("the guest agent's connection ended before the command finished")

// Relay passes frames between a client (the CLI, through the daemon) and the agent in a guest
// until the command has ended or either side goes away. It checks only the direction of each
// frame: what the command is and what it does is for the agent to judge. It returns nil when the
// agent reported the exit status (or the client left), and closes the guest's connection, which
// makes the agent hang up a command that is still running. Closing the client is left to the
// caller, which may want to say why.
func Relay(client, guest FrameConn) error {
	toGuest := make(chan error, 1)
	go func() {
		for {
			f, err := client.ReadFrame()
			if err != nil {
				toGuest <- nil // the client left
				return
			}
			if !FromHost(f.Type) {
				toGuest <- fmt.Errorf("frame type %d is not one a client may send", f.Type)
				return
			}
			if err := guest.WriteFrame(f); err != nil {
				toGuest <- ErrAgentGone
				return
			}
		}
	}()

	result := make(chan error, 1)
	go func() {
		for {
			f, err := guest.ReadFrame()
			if err != nil {
				result <- ErrAgentGone
				return
			}
			if FromHost(f.Type) {
				result <- fmt.Errorf("the guest agent sent an unexpected frame (type %d)", f.Type)
				return
			}
			if err := client.WriteFrame(f); err != nil {
				result <- err
				return
			}
			if f.Type == TypeExit || f.Type == TypeError {
				result <- nil
				return
			}
		}
	}()

	var err error
	select {
	case err = <-result:
	case err = <-toGuest: // nil when the client left: closing the guest's connection makes the agent hang up the command
	}
	guest.Close()
	return err
}
