package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// CreateOptions describes a container to create.
type CreateOptions struct {
	Name        string
	Hostname    string // default: Name
	Image       string
	Cmd         []string // overrides the image's command when set
	Env         []string
	Labels      map[string]string
	WorkingDir  string
	NetworkMode string // "none", "bridge", "host", ... as the engine understands it; empty is the engine's default
	MemoryBytes int64  // 0: unlimited
	NanoCPUs    int64  // 0: unlimited; one CPU is 1e9
	Ports       []PortBinding
	Binds       []string // "source:target[:options]", as the engine API takes them: a host path or a volume name as the source
}

// PortBinding publishes a container port on the host.
type PortBinding struct {
	HostIP        string // empty: every address
	HostPort      uint16
	ContainerPort uint16
	Proto         string // "tcp" or "udp"
}

type hostBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:"HostPort"`
}

type createBody struct {
	Image      string            `json:"Image"`
	Hostname   string            `json:"Hostname,omitempty"`
	Cmd        []string          `json:"Cmd,omitempty"`
	Env        []string          `json:"Env,omitempty"`
	Labels     map[string]string `json:"Labels,omitempty"`
	WorkingDir string            `json:"WorkingDir,omitempty"`
	// ExposedPorts and HostConfig.PortBindings are how the engine API publishes ports: the first names the
	// container ports, the second where they appear on the host.
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	HostConfig   struct {
		NetworkMode  string                   `json:"NetworkMode,omitempty"`
		Memory       int64                    `json:"Memory,omitempty"`
		NanoCpus     int64                    `json:"NanoCpus,omitempty"`
		PortBindings map[string][]hostBinding `json:"PortBindings,omitempty"`
		Binds        []string                 `json:"Binds,omitempty"`
	} `json:"HostConfig"`
}

// Create makes a container (it does not start it) and returns its id.
func (c *Client) Create(ctx context.Context, o CreateOptions) (string, error) {
	var b createBody
	b.Image, b.Hostname, b.Cmd, b.Env, b.Labels, b.WorkingDir = o.Image, o.Name, o.Cmd, o.Env, o.Labels, o.WorkingDir
	if o.Hostname != "" {
		b.Hostname = o.Hostname
	}
	b.HostConfig.NetworkMode, b.HostConfig.Memory, b.HostConfig.NanoCpus = o.NetworkMode, o.MemoryBytes, o.NanoCPUs
	b.HostConfig.Binds = o.Binds
	if len(o.Ports) > 0 {
		b.ExposedPorts = map[string]struct{}{}
		b.HostConfig.PortBindings = map[string][]hostBinding{}
		for _, p := range o.Ports {
			key := strconv.Itoa(int(p.ContainerPort)) + "/" + p.Proto
			b.ExposedPorts[key] = struct{}{}
			b.HostConfig.PortBindings[key] = append(b.HostConfig.PortBindings[key], hostBinding{HostIP: p.HostIP, HostPort: strconv.Itoa(int(p.HostPort))})
		}
	}
	var out struct {
		ID string `json:"Id"`
	}
	q := url.Values{"name": {o.Name}}
	if err := c.json(ctx, http.MethodPost, "/containers/create", q, b, &out); err != nil {
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("engine: create returned no container id")
	}
	return out.ID, nil
}

// Start starts a container; one that already runs is not an error.
func (c *Client) Start(ctx context.Context, id string) error {
	return c.json(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// Stop asks the container to stop and kills it after grace. A container that is not running is not an error.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	return c.json(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/stop", q, nil, nil)
}

// Kill sends SIGKILL.
func (c *Client) Kill(ctx context.Context, id string) error {
	return c.json(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/kill", url.Values{"signal": {"SIGKILL"}}, nil, nil)
}

// Remove deletes a container, running or not. With volumes it also deletes the anonymous volumes the container
// owns, which is where an image that declares VOLUME (a database, say) keeps its data: only for a container that is
// going away for good.
func (c *Client) Remove(ctx context.Context, id string, volumes bool) error {
	return c.json(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"true"}, "v": {strconv.FormatBool(volumes)}}, nil, nil)
}

// State is a container's state as the engine reports it.
type State struct {
	Status     string `json:"Status"` // created, running, paused, restarting, removing, exited, dead
	Running    bool   `json:"Running"`
	Pid        int    `json:"Pid"`
	ExitCode   int    `json:"ExitCode"`
	Error      string `json:"Error"`
	StartedAt  string `json:"StartedAt"`
	FinishedAt string `json:"FinishedAt"`
}

// Container is what Inspect reports.
type Container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"` // without the leading slash
	State  State  `json:"State"`
	Config struct {
		Image  string            `json:"Image"`
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		Memory   int64 `json:"Memory"`
		NanoCpus int64 `json:"NanoCpus"`
	} `json:"HostConfig"`
	Mounts []Mount `json:"Mounts"`
}

// Mount is one mount of a container: a bind of a host path, or a volume (Name), which is anonymous when the engine
// made it for an image's VOLUME line.
type Mount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

// Inspect returns one container; ErrNotFound if there is none.
func (c *Client) Inspect(ctx context.Context, id string) (*Container, error) {
	var ct Container
	if err := c.json(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &ct); err != nil {
		return nil, err
	}
	ct.Name = strings.TrimPrefix(ct.Name, "/")
	return &ct, nil
}

// Summary is one entry of List.
type Summary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

// List returns the containers (all, including stopped) that carry a label.
func (c *Client) List(ctx context.Context, label string) ([]Summary, error) {
	f, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []Summary
	err := c.json(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"true"}, "filters": {string(f)}}, nil, &out)
	return out, err
}

// imageRefRe is what an image reference may be made of: a registry host, repository path, tag and digest, nothing that means
// something in a URL (no ?, #, %, space or backslash).
var imageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/-]*$`)

// checkImageRef refuses a reference that could change the address it is put into: the engine takes the reference as part of a
// path, where slashes are allowed, so "..", an empty segment or a query would reach another endpoint.
func checkImageRef(ref string) error {
	if !imageRefRe.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, "//") || len(ref) > 512 {
		return fmt.Errorf("%q is not an image reference", ref)
	}
	return nil
}

// HasImage reports whether the engine already has an image.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	if err := checkImageRef(ref); err != nil {
		return false, err
	}
	err := c.json(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Pull downloads an image. The engine streams progress as JSON lines; an error in the middle of
// the stream arrives with a success status, so the stream has to be read to find it. Progress
// lines (status text) are written to progress when it is not nil.
func (c *Client) Pull(ctx context.Context, ref string, progress io.Writer) error {
	if err := checkImageRef(ref); err != nil {
		return err
	}
	name, tag := splitRef(ref)
	q := url.Values{"fromImage": {name}}
	if tag != "" {
		q.Set("tag", tag)
	}
	resp, err := c.do(ctx, http.MethodPost, "/images/create", q, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m struct {
			Status string `json:"status"`
			ID     string `json:"id"`
			Error  string `json:"error"`
			Stream string `json:"stream"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
		if progress != nil {
			switch {
			case m.Status != "" && m.ID != "":
				fmt.Fprintf(progress, "%s: %s\n", m.ID, m.Status)
			case m.Status != "":
				fmt.Fprintln(progress, m.Status)
			case m.Stream != "":
				fmt.Fprint(progress, m.Stream)
			}
		}
	}
	return sc.Err()
}

// splitRef separates the tag of an image reference: "nginx:1.27" is ("nginx", "1.27"). A digest
// reference (name@sha256:...) is passed whole as the name; a colon in a registry host with a port
// ("localhost:5000/app") is not a tag.
func splitRef(ref string) (name, tag string) {
	if strings.Contains(ref, "@") {
		return ref, ""
	}
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i+1:], "/") {
		return ref, ""
	}
	return ref[:i], ref[i+1:]
}

// UpdateLimits changes the CPU and memory limits of a container while it runs. Both must be positive: the
// engines read 0 as "leave as it is", so lifting a limit is not something this can do.
func (c *Client) UpdateLimits(ctx context.Context, id string, memoryBytes, nanoCPUs int64) error {
	if memoryBytes <= 0 || nanoCPUs <= 0 {
		return errors.New("a live update needs both a memory and a CPU limit")
	}
	body := map[string]any{"Memory": memoryBytes, "MemorySwap": memoryBytes, "NanoCpus": nanoCPUs} // no swap: the limit is the limit
	return c.json(ctx, http.MethodPost, "/containers/"+url.PathEscape(id)+"/update", nil, body, nil)
}

// Usage is what the engine reports a container uses right now.
type Usage struct {
	CPUNanos  uint64 // cumulative
	MemBytes  uint64 // in use, without the page cache the engine itself leaves out
	MemLimit  uint64
	DiskRead  uint64
	DiskWrite uint64
	NetRx     uint64 // summed over the container's interfaces
	NetTx     uint64
	HasNet    bool // the engine knows of an interface (a container with network mode none has none)
}

// Usage takes one reading of a running container.
func (c *Client) Usage(ctx context.Context, id string) (*Usage, error) {
	var raw struct {
		CPU struct {
			Usage struct {
				Total uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
		} `json:"cpu_stats"`
		Mem struct {
			Usage uint64            `json:"usage"`
			Limit uint64            `json:"limit"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
		Networks map[string]struct {
			Rx uint64 `json:"rx_bytes"`
			Tx uint64 `json:"tx_bytes"`
		} `json:"networks"`
		Blkio struct {
			Bytes []struct {
				Op    string `json:"op"`
				Value uint64 `json:"value"`
			} `json:"io_service_bytes_recursive"`
		} `json:"blkio_stats"`
	}
	q := url.Values{"stream": {"false"}, "one-shot": {"true"}}
	if err := c.json(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/stats", q, nil, &raw); err != nil {
		return nil, err
	}
	u := &Usage{CPUNanos: raw.CPU.Usage.Total, MemBytes: raw.Mem.Usage, MemLimit: raw.Mem.Limit}
	// The page cache counts as used but is given back under pressure; docker stats leaves it out, and so do we.
	for _, k := range []string{"inactive_file", "total_inactive_file", "cache"} {
		if v, ok := raw.Mem.Stats[k]; ok && v <= u.MemBytes {
			u.MemBytes -= v
			break
		}
	}
	for _, n := range raw.Networks {
		u.NetRx, u.NetTx, u.HasNet = u.NetRx+n.Rx, u.NetTx+n.Tx, true
	}
	for _, b := range raw.Blkio.Bytes {
		switch strings.ToLower(b.Op) {
		case "read":
			u.DiskRead += b.Value
		case "write":
			u.DiskWrite += b.Value
		}
	}
	return u, nil
}
