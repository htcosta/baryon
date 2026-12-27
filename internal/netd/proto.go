package netd

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Requests. The list is the whole of what the helper does.
const (
	OpNetworks = "networks" // what may the caller use
	OpOpen     = "open"     // take a network: its sockets for DHCP and DNS come back as descriptors
	OpTap      = "tap"      // a tap device for a VM, the caller's own
	OpUntap    = "untap"
	OpLink     = "link" // put a container of the caller's on a network
)

// Request is what a client asks. Which fields count depends on Op.
type Request struct {
	Op      string `json:"op"`
	Network string `json:"network,omitempty"`
	Name    string `json:"name,omitempty"` // the logical name of a tap, or of the host end of a link (TapName)
	PID     int    `json:"pid,omitempty"`  // link: a process of the container
	IfName  string `json:"ifname,omitempty"`
	MAC     string `json:"mac,omitempty"`
	Addr    string `json:"addr,omitempty"` // link: the container's address with the network's prefix length
	Gateway string `json:"gateway,omitempty"`
	// Lease, on open, takes a network again without new sockets, after the helper was restarted. The DHCP socket the helper gave for
	// it comes with the request, as the proof that the caller is the one serving the network.
	Lease bool `json:"lease,omitempty"`
}

// Error codes of an answer.
const (
	CodeDenied      = "denied"      // the caller may not
	CodeBusy        = "busy"        // somebody else holds the network
	CodeInvalid     = "invalid"     // the request is not one the helper will do
	CodeLimit       = "limit"       // the caller has as many as they may
	CodeUnavailable = "unavailable" // the network could not be brought up, or the host failed
)

// NetworkInfo is a network as the caller sees it.
type NetworkInfo struct {
	Name     string `json:"name"`
	Mode     string `json:"mode"`
	Bridge   string `json:"bridge"`
	Subnet   string `json:"subnet,omitempty"`
	Gateway  string `json:"gateway,omitempty"`
	Isolated bool   `json:"isolated,omitempty"`
	Up       bool   `json:"up"`
	Error    string `json:"error,omitempty"`   // why not, when it is not up
	HeldBy   string `json:"held_by,omitempty"` // "you", "another user" or empty
}

// Response answers one request.
type Response struct {
	OK       bool          `json:"ok"`
	Code     string        `json:"code,omitempty"`
	Error    string        `json:"error,omitempty"`
	Networks []NetworkInfo `json:"networks,omitempty"`
	Name     string        `json:"name,omitempty"`
	// FDs names the descriptors that came with the answer, in order: "dhcp", "dns-udp", "dns-tcp".
	FDs []string `json:"fds,omitempty"`
}

// Error is an answer that says no.
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return "bunk netd: " + e.Msg }

// Sentinels for errors.Is.
var (
	ErrDenied      = errors.New("denied")
	ErrBusy        = errors.New("busy")
	ErrInvalid     = errors.New("invalid request")
	ErrLimit       = errors.New("limit reached")
	ErrUnavailable = errors.New("unavailable")
)

func (e *Error) Is(target error) bool {
	switch target {
	case ErrDenied:
		return e.Code == CodeDenied
	case ErrBusy:
		return e.Code == CodeBusy
	case ErrInvalid:
		return e.Code == CodeInvalid
	case ErrLimit:
		return e.Code == CodeLimit
	case ErrUnavailable:
		return e.Code == CodeUnavailable
	}
	return false
}

// maxFrame bounds a message: nothing the helper says or hears is large.
const maxFrame = 64 << 10

// maxFDs is how many descriptors one message may carry.
const maxFDs = 4

// writeMsg sends v as a frame (4 bytes of length, then JSON), with files as descriptors on its first byte.
func writeMsg(c *net.UnixConn, v any, files []*os.File) error {
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	return writeFDs(c, v, fds)
}

// writeFDs is writeMsg for descriptors that are not files of their own: File.Fd would make a socket that is being served blocking.
func writeFDs(c *net.UnixConn, v any, fds []int) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(body) > maxFrame {
		return fmt.Errorf("message of %d bytes is too large", len(body))
	}
	buf := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(buf, uint32(len(body)))
	copy(buf[4:], body)
	var oob []byte
	if len(fds) > 0 {
		oob = unix.UnixRights(fds...)
	}
	n, _, err := c.WriteMsgUnix(buf, oob, nil)
	if err != nil {
		return err
	}
	for n < len(buf) {
		m, err := c.Write(buf[n:])
		if err != nil {
			return err
		}
		n += m
	}
	return nil
}

// readMsg reads one frame into out and returns the descriptors that came with it. Descriptors that arrive when none are wanted
// (allowFDs 0), or more than allowed, are closed and are an error: a client cannot make the helper hold files for it.
func readMsg(c *net.UnixConn, out any, allowFDs int) (files []*os.File, err error) {
	defer func() {
		if err != nil {
			for _, f := range files {
				f.Close()
			}
			files = nil
		}
	}()
	fill := func(p []byte) error {
		for off := 0; off < len(p); {
			oob := make([]byte, unix.CmsgSpace(4*maxFDs))
			n, oobn, flags, _, rerr := c.ReadMsgUnix(p[off:], oob)
			if oobn > 0 {
				msgs, perr := unix.ParseSocketControlMessage(oob[:oobn])
				if perr == nil {
					for _, m := range msgs {
						fds, ferr := unix.ParseUnixRights(&m)
						if ferr != nil {
							continue
						}
						for _, fd := range fds {
							files = append(files, os.NewFile(uintptr(fd), "received"))
						}
					}
				}
			}
			if flags&unix.MSG_CTRUNC != 0 {
				return errors.New("descriptors were dropped: the message carried too many")
			}
			off += n
			if rerr != nil && off < len(p) {
				if rerr == io.EOF && off > 0 {
					return io.ErrUnexpectedEOF
				}
				return rerr
			}
		}
		return nil
	}
	var head [4]byte
	if err := fill(head[:]); err != nil {
		return files, err
	}
	n := binary.BigEndian.Uint32(head[:])
	if n == 0 || n > maxFrame {
		return files, fmt.Errorf("a frame of %d bytes", n)
	}
	c.SetReadDeadline(time.Now().Add(10 * time.Second)) // the rest of a frame that has begun comes at once
	body := make([]byte, n)
	err = fill(body)
	c.SetReadDeadline(time.Time{})
	if err != nil {
		return files, err
	}
	if len(files) > allowFDs {
		return files, fmt.Errorf("%d descriptors with a message that may carry %d", len(files), allowFDs)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return files, fmt.Errorf("a message that is not understood: %w", err)
	}
	return files, nil
}
