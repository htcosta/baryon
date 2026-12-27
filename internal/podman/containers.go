package podman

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
	NetworkMode string // "none", "bridge", "host", ... as Podman understands it; empty is Podman's default
	MemoryBytes int64  // 0: unlimited
	NanoCPUs    int64  // 0: unlimited; one CPU is 1e9
	Ports       []PortBinding
	Binds       []string // "source:target[:options]", as Podman API takes them: a host path or a volume name as the source
}

// PortBinding publishes a container port on the host.
type PortBinding struct {
	HostIP        string // empty: every address
	HostPort      uint16
	ContainerPort uint16
	Proto         string // "tcp" or "udp"
}

// A container is made from Podman's SpecGenerator (POST /libpod/containers/create). Only the fields baryon sets are here, with the
// names Podman gives them in JSON (pkg/specgen in Podman's source; docs/podman-api.md).
type specGenerator struct {
	Name           string            `json:"name"`
	Hostname       string            `json:"hostname,omitempty"`
	Image          string            `json:"image"`
	Command        []string          `json:"command,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	WorkDir        string            `json:"work_dir,omitempty"`
	NetNS          *namespace        `json:"netns,omitempty"`
	UtsNS          *namespace        `json:"utsns,omitempty"`
	PortMappings   []portMapping     `json:"portmappings,omitempty"`
	Mounts         []ociMount        `json:"mounts,omitempty"`
	Volumes        []namedVolume     `json:"volumes,omitempty"`
	ResourceLimits *resourceLimits   `json:"resource_limits,omitempty"`
	Terminal       bool              `json:"terminal"`
	Stdin          bool              `json:"stdin"`
}

type namespace struct {
	NSMode string `json:"nsmode"`
}

type portMapping struct {
	HostIP        string `json:"host_ip,omitempty"`
	HostPort      uint16 `json:"host_port,omitempty"`
	ContainerPort uint16 `json:"container_port"`
	Range         uint16 `json:"range,omitempty"`
	Protocol      string `json:"protocol,omitempty"`
}

// ociMount is a bind mount, as the OCI runtime spec writes one.
type ociMount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
}

// namedVolume has no JSON tags in Podman, so its fields go by their Go names.
type namedVolume struct {
	Name    string   `json:"Name,omitempty"`
	Dest    string   `json:"Dest"`
	Options []string `json:"Options,omitempty"`
}

type resourceLimits struct {
	Memory *memoryLimits `json:"memory,omitempty"`
	CPU    *cpuLimits    `json:"cpu,omitempty"`
}

type memoryLimits struct {
	Limit int64 `json:"limit"`
	Swap  int64 `json:"swap"` // the same as the limit: no swap, the limit is the limit
}

type cpuLimits struct {
	Quota  int64  `json:"quota"`
	Period uint64 `json:"period"`
}

// cpuPeriod is the CFS period baryon sets with a quota: 100 ms, the kernel's default. A limit of n CPUs is a quota of n periods.
const cpuPeriod = 100_000

func limitsFor(memoryBytes, nanoCPUs int64) *resourceLimits {
	if memoryBytes <= 0 && nanoCPUs <= 0 {
		return nil
	}
	r := &resourceLimits{}
	if memoryBytes > 0 {
		r.Memory = &memoryLimits{Limit: memoryBytes, Swap: memoryBytes}
	}
	if nanoCPUs > 0 {
		r.CPU = &cpuLimits{Quota: nanoCPUs * cpuPeriod / 1_000_000_000, Period: cpuPeriod}
	}
	return r
}

// envMap turns KEY=value entries into the map Podman takes. A later entry wins, as in a shell; an entry with no "=" is refused.
func envMap(env []string) (map[string]string, error) {
	if len(env) == 0 {
		return nil, nil
	}
	m := make(map[string]string, len(env))
	for _, e := range env {
		k, v, ok := strings.Cut(e, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("environment variable %q must be KEY=value", e)
		}
		m[k] = v
	}
	return m, nil
}

// mountFor reads a bind "SOURCE:TARGET[:options]" (options are comma separated): a source that is an absolute path is a bind
// mount of a host path, anything else is the name of a Podman volume.
func mountFor(bind string) (bm *ociMount, nv *namedVolume, err error) {
	parts := strings.SplitN(bind, ":", 3)
	if len(parts) < 2 || parts[0] == "" || !strings.HasPrefix(parts[1], "/") {
		return nil, nil, fmt.Errorf("volume %q must be SOURCE:/TARGET[:options]", bind)
	}
	var opts []string
	if len(parts) == 3 && parts[2] != "" {
		opts = strings.Split(parts[2], ",")
	}
	if strings.HasPrefix(parts[0], "/") {
		return &ociMount{Destination: parts[1], Type: "bind", Source: parts[0], Options: append([]string{"rbind"}, opts...)}, nil, nil
	}
	return nil, &namedVolume{Name: parts[0], Dest: parts[1], Options: opts}, nil
}

// Create makes a container (it does not start it) and returns its id.
func (c *Client) Create(ctx context.Context, o CreateOptions) (string, error) {
	// The hostname needs a UTS namespace of its own, and the default is the host's containers.conf's to give (the official Podman image
	// sets "host"): baryon asks for what it relies on.
	b := specGenerator{Name: o.Name, Hostname: o.Hostname, Image: o.Image, Command: o.Cmd, Labels: o.Labels, WorkDir: o.WorkingDir, UtsNS: &namespace{NSMode: "private"}}
	if b.Hostname == "" {
		b.Hostname = o.Name
	}
	var err error
	if b.Env, err = envMap(o.Env); err != nil {
		return "", err
	}
	if o.NetworkMode != "" {
		b.NetNS = &namespace{NSMode: o.NetworkMode}
	}
	b.ResourceLimits = limitsFor(o.MemoryBytes, o.NanoCPUs)
	for _, p := range o.Ports {
		b.PortMappings = append(b.PortMappings, portMapping{HostIP: p.HostIP, HostPort: p.HostPort, ContainerPort: p.ContainerPort, Range: 1, Protocol: p.Proto})
	}
	for _, bind := range o.Binds {
		m, v, err := mountFor(bind)
		if err != nil {
			return "", err
		}
		if m != nil {
			b.Mounts = append(b.Mounts, *m)
		} else {
			b.Volumes = append(b.Volumes, *v)
		}
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := c.json(ctx, http.MethodPost, "/libpod/containers/create", nil, b, &out); err != nil {
		// Podman 6.2 answers a name that is taken with a 500 (its source suggests a 409); the sentence is the only thing that says so.
		var pe *Error
		if errors.As(err, &pe) && pe.Status == http.StatusInternalServerError && strings.Contains(pe.Message, "is already in use") {
			return "", &Error{Status: http.StatusConflict, Message: pe.Message}
		}
		return "", err
	}
	if out.ID == "" {
		return "", errors.New("podman: create returned no container id")
	}
	return out.ID, nil
}

// Start starts a container; one that already runs is not an error.
func (c *Client) Start(ctx context.Context, id string) error {
	return c.json(ctx, http.MethodPost, "/libpod/containers/"+url.PathEscape(id)+"/start", nil, nil, nil)
}

// Stop asks the container to stop and kills it after grace. A container that is not running is not an error.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"timeout": {strconv.Itoa(int(grace.Seconds()))}}
	return c.json(ctx, http.MethodPost, "/libpod/containers/"+url.PathEscape(id)+"/stop", q, nil, nil)
}

// Kill sends SIGKILL.
func (c *Client) Kill(ctx context.Context, id string) error {
	return c.json(ctx, http.MethodPost, "/libpod/containers/"+url.PathEscape(id)+"/kill", url.Values{"signal": {"SIGKILL"}}, nil, nil)
}

// Remove deletes a container, running or not. With volumes it also deletes the anonymous volumes the container
// owns, which is where an image that declares VOLUME (a database, say) keeps its data: only for a container that is
// going away for good.
func (c *Client) Remove(ctx context.Context, id string, volumes bool) error {
	return c.json(ctx, http.MethodDelete, "/libpod/containers/"+url.PathEscape(id), url.Values{"force": {"true"}, "v": {strconv.FormatBool(volumes)}}, nil, nil)
}

// State is a container's state as Podman reports it.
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
	Mounts          []Mount `json:"Mounts"`
	NetworkSettings struct {
		// SandboxKey is the path of the container's network namespace: for a container with no network of its own, /proc/PID/ns/net of
		// its init process.
		SandboxKey string `json:"SandboxKey"`
	} `json:"NetworkSettings"`
}

// Mount is one mount of a container: a bind of a host path, or a volume (Name), which is anonymous when Podman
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
	if err := c.json(ctx, http.MethodGet, "/libpod/containers/"+url.PathEscape(id)+"/json", nil, nil, &ct); err != nil {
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
	err := c.json(ctx, http.MethodGet, "/libpod/containers/json", url.Values{"all": {"true"}, "filters": {string(f)}}, nil, &out)
	return out, err
}

// imageRefRe is what an image reference may be made of: a registry host, repository path, tag and digest, nothing that means
// something in a URL (no ?, #, %, space or backslash).
var imageRefRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/-]*$`)

// checkImageRef refuses a reference that could change the address it is put into: Podman takes the reference as part of a
// path, where slashes are allowed, so "..", an empty segment or a query would reach another endpoint.
func checkImageRef(ref string) error {
	if !imageRefRe.MatchString(ref) || strings.Contains(ref, "..") || strings.Contains(ref, "//") || len(ref) > 512 {
		return fmt.Errorf("%q is not an image reference", ref)
	}
	return nil
}

// HasImage reports whether Podman already has an image.
func (c *Client) HasImage(ctx context.Context, ref string) (bool, error) {
	if err := checkImageRef(ref); err != nil {
		return false, err
	}
	err := c.json(ctx, http.MethodGet, "/libpod/images/"+ref+"/exists", nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Pull downloads an image if Podman does not have it (policy "missing": Podman's own default is "always"). It streams reports
// ({"stream": text, "error": text, "images": [ids], "id": id}); the text lines are written to progress when it is not nil. A pull
// that fails is an HTTP error, and an error report in the stream is one too.
func (c *Client) Pull(ctx context.Context, ref string, progress io.Writer) error {
	if err := checkImageRef(ref); err != nil {
		return err
	}
	resp, err := c.do(ctx, http.MethodPost, "/libpod/images/pull", url.Values{"reference": {ref}, "policy": {"missing"}}, nil)
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, m.Error)
		}
		if progress != nil && m.Stream != "" {
			fmt.Fprint(progress, m.Stream)
		}
	}
	return sc.Err()
}

// UpdateLimits changes the CPU and memory limits of a container, running or not. Both must be positive: lifting a limit is not
// something this does. The body is an OCI LinuxResources at the top level, which is what Podman's update takes.
func (c *Client) UpdateLimits(ctx context.Context, id string, memoryBytes, nanoCPUs int64) error {
	if memoryBytes <= 0 || nanoCPUs <= 0 {
		return errors.New("a live update needs both a memory and a CPU limit")
	}
	return c.json(ctx, http.MethodPost, "/libpod/containers/"+url.PathEscape(id)+"/update", nil, limitsFor(memoryBytes, nanoCPUs), nil)
}

// Usage is what Podman reports a container uses right now.
type Usage struct {
	CPUNanos  uint64 // cumulative
	MemBytes  uint64 // in use, without the page cache Podman itself leaves out
	MemLimit  uint64
	DiskRead  uint64
	DiskWrite uint64
	NetRx     uint64 // summed over the container's interfaces
	NetTx     uint64
	HasNet    bool // Podman knows of an interface (a container with network mode none has none)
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
	if err := c.json(ctx, http.MethodGet, "/libpod/containers/"+url.PathEscape(id)+"/stats", q, nil, &raw); err != nil {
		return nil, err
	}
	u := &Usage{CPUNanos: raw.CPU.Usage.Total, MemBytes: raw.Mem.Usage, MemLimit: raw.Mem.Limit}
	// The page cache counts as used but is given back under pressure; podman stats leaves it out, and so do we.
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
