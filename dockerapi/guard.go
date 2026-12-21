package dockerapi

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// What verifying an update, and undoing it, needs from the daemon.
//
// Recreate does a replacement in one call, and for a service that is not
// verified it still does. A verified one is replaced in steps, because
// something has to happen between them: the old container's files are copied
// while it is stopped and before it is removed, and its configuration is kept
// so that a failed verification can put it back. These are those steps, each
// as plain as the daemon's own verb.

// Mount is one of a container's mounts, as the daemon reports it.
type Mount struct {
	Type        string `json:"Type"`
	Name        string `json:"Name"`
	Source      string `json:"Source"`
	Destination string `json:"Destination"`
	RW          bool   `json:"RW"`
}

// Healthcheck is a container's effective healthcheck: the compose file's, or
// the image's when the file sets none. Durations as the daemon applies them,
// its defaults filled in.
type Healthcheck struct {
	Test        []string
	Interval    time.Duration
	Timeout     time.Duration
	StartPeriod time.Duration
	Retries     int
}

// The daemon's defaults for a healthcheck that leaves a field out.
const (
	defaultHealthInterval = 30 * time.Second
	defaultHealthTimeout  = 30 * time.Second
	defaultHealthRetries  = 3
)

// Container is one container as it was when it was inspected: what a guarded
// apply reads before it touches anything, and what a rollback recreates.
type Container struct {
	ID   string
	Name string
	// Image is the reference it was created from, as written (tag and
	// digest), not the image id.
	Image string
	// ImageID is the image it runs, by id: what is removed once it is no
	// longer needed.
	ImageID string
	// Project is its compose project, from its label.
	Project string
	Labels  map[string]string
	// Health is nil when it has no healthcheck, or one set to NONE.
	Health  *Healthcheck
	Mounts  []Mount
	Running bool

	// raw is the whole inspect output, so a container recreated from this is
	// the one that was inspected, not the fields named above.
	raw []byte
}

// Inspect reads a compose service's container in duva's project.
func Inspect(service string) (Container, error) {
	id, err := findContainer(service)
	if err != nil {
		return Container{}, err
	}
	raw, err := dockerDo(http.MethodGet, "/containers/"+id+"/json", nil)
	if err != nil {
		return Container{}, fmt.Errorf("inspecting %s: %w", service, err)
	}
	return parseContainer(raw)
}

func parseContainer(raw []byte) (Container, error) {
	var c struct {
		ID      string `json:"Id"`
		Name    string `json:"Name"`
		ImageID string `json:"Image"`
		Config  struct {
			Image       string            `json:"Image"`
			Labels      map[string]string `json:"Labels"`
			Healthcheck *struct {
				Test        []string `json:"Test"`
				Interval    int64    `json:"Interval"`
				Timeout     int64    `json:"Timeout"`
				StartPeriod int64    `json:"StartPeriod"`
				Retries     int      `json:"Retries"`
			} `json:"Healthcheck"`
		} `json:"Config"`
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		Mounts []Mount `json:"Mounts"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return Container{}, fmt.Errorf("reading a container's configuration: %w", err)
	}
	out := Container{
		ID:      c.ID,
		Name:    strings.TrimPrefix(c.Name, "/"),
		Image:   c.Config.Image,
		ImageID: c.ImageID,
		Project: c.Config.Labels["com.docker.compose.project"],
		Labels:  c.Config.Labels,
		Mounts:  c.Mounts,
		Running: c.State.Running,
		raw:     raw,
	}
	if out.Labels == nil {
		out.Labels = map[string]string{}
	}
	if h := c.Config.Healthcheck; h != nil && len(h.Test) > 0 && h.Test[0] != "NONE" {
		out.Health = &Healthcheck{
			Test:        h.Test,
			Interval:    orDefault(time.Duration(h.Interval), defaultHealthInterval),
			Timeout:     orDefault(time.Duration(h.Timeout), defaultHealthTimeout),
			StartPeriod: time.Duration(h.StartPeriod),
			Retries:     h.Retries,
		}
		if out.Health.Retries == 0 {
			out.Health.Retries = defaultHealthRetries
		}
	}
	return out, nil
}

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

// Stop stops a container. One already stopped is not an error.
func Stop(id string) error {
	_, err := dockerDo(http.MethodPost, "/containers/"+id+"/stop?t=10", nil)
	return err
}

// Remove removes a container, running or not. Its volumes are left: a named
// volume is somebody's data, and an anonymous one is carried to the
// replacement by name.
func Remove(id string) error {
	_, err := dockerDo(http.MethodDelete, "/containers/"+id+"?force=true", nil)
	return err
}

// Start starts a container.
func Start(id string) error {
	_, err := dockerDo(http.MethodPost, "/containers/"+id+"/start", nil)
	return err
}

// Create creates a container from an inspected one, under its name, with the
// image swapped -- the same payload Recreate builds -- and returns its id. It
// is not started.
func Create(c Container, image string) (string, error) {
	var spec containerSpec
	if err := json.Unmarshal(c.raw, &spec); err != nil {
		return "", fmt.Errorf("reading the configuration of %s: %w", c.Name, err)
	}
	created, err := dockerDo(http.MethodPost,
		"/containers/create?name="+url.QueryEscape(c.Name), createSpec(spec, image))
	if err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(created, &out); err != nil || out.ID == "" {
		return "", fmt.Errorf("creating %s: no id in %s", c.Name, strings.TrimSpace(string(created)))
	}
	return out.ID, nil
}

// State is what a container is doing, for deciding whether an update works.
type State struct {
	Running  bool
	ExitCode int
	// Health is starting, healthy or unhealthy; empty without a healthcheck.
	Health string
	// HealthOutput is what the latest healthcheck said.
	HealthOutput string
	// RestartCount and StartedAt change whenever the container is restarted,
	// by its restart policy or by anything else.
	RestartCount int
	StartedAt    string
	// ImageID is the image it runs, by id.
	ImageID string
}

// ContainerState reads a container's state.
func ContainerState(id string) (State, error) {
	raw, err := dockerDo(http.MethodGet, "/containers/"+id+"/json", nil)
	if err != nil {
		return State{}, err
	}
	return parseState(raw)
}

func parseState(raw []byte) (State, error) {
	var c struct {
		RestartCount int    `json:"RestartCount"`
		ImageID      string `json:"Image"`
		State        struct {
			Running   bool   `json:"Running"`
			ExitCode  int    `json:"ExitCode"`
			StartedAt string `json:"StartedAt"`
			Health    *struct {
				Status string `json:"Status"`
				Log    []struct {
					Output string `json:"Output"`
				} `json:"Log"`
			} `json:"Health"`
		} `json:"State"`
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return State{}, fmt.Errorf("reading a container's state: %w", err)
	}
	st := State{
		Running:      c.State.Running,
		ExitCode:     c.State.ExitCode,
		RestartCount: c.RestartCount,
		StartedAt:    c.State.StartedAt,
		ImageID:      c.ImageID,
	}
	if h := c.State.Health; h != nil {
		st.Health = h.Status
		if n := len(h.Log); n > 0 {
			st.HealthOutput = strings.TrimSpace(h.Log[n-1].Output)
		}
	}
	return st, nil
}

// RemoveImage removes an image by id, never forced: the daemon refuses one a
// container still uses, or that carries another tag, which is what keeps an
// image duva did not put there -- one built locally and run now and then --
// safe from this.
func RemoveImage(id string) error {
	_, err := dockerDo(http.MethodDelete, "/images/"+url.PathEscape(id)+"?force=false", nil)
	return err
}

// RepoImages lists the ids of the local images of a repository (a name with
// no tag or digest, as compose writes it), by any of their tags or digests.
//
// Matched here rather than with the daemon's reference filter, so an image
// known only by digest -- what pulling a pinned reference leaves -- is
// found as surely as a tagged one.
func RepoImages(repo string) ([]string, error) {
	raw, err := dockerDo(http.MethodGet, "/images/json", nil)
	if err != nil {
		return nil, err
	}
	var images []imageSummary
	if err := json.Unmarshal(raw, &images); err != nil {
		return nil, fmt.Errorf("listing images: %w", err)
	}
	return imagesOf(repo, images), nil
}

// imageSummary is one image as the daemon lists them.
type imageSummary struct {
	ID          string   `json:"Id"`
	RepoTags    []string `json:"RepoTags"`
	RepoDigests []string `json:"RepoDigests"`
}

func imagesOf(repo string, images []imageSummary) []string {
	var out []string
	for _, img := range images {
		for _, ref := range append(append([]string{}, img.RepoTags...), img.RepoDigests...) {
			if name, _ := splitRef(ref); SameRepository(name, repo) {
				out = append(out, img.ID)
				break
			}
		}
	}
	return out
}

// SameRepository reports whether two repository names, with no tag or
// digest, name one repository: equal once a Docker Hub name is written the
// way the daemon lists it (see hubRepo).
func SameRepository(a, b string) bool { return hubRepo(a) == hubRepo(b) }

// hubRepo writes a Docker Hub repository the one way the daemon lists it:
// without docker.io/, index.docker.io/ or registry-1.docker.io/ in front,
// and without library/ for an official image. So docker.io/library/nginx,
// library/nginx and nginx are one repository, and
// docker.io/happierdev/relay-server is happierdev/relay-server -- which is
// how a compose file and `docker images` can write the same image.
//
// A repository on any other registry is left exactly as written: the
// daemon lists those with their host. Nothing broader -- no prefix or
// substring -- is a match.
func hubRepo(name string) string {
	for _, hub := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		if rest, ok := strings.CutPrefix(name, hub); ok {
			name = rest
			break
		}
	}
	if first, _, ok := strings.Cut(name, "/"); ok && (strings.ContainsAny(first, ".:") || first == "localhost") {
		return name
	}
	return strings.TrimPrefix(name, "library/")
}

// UsedImages is the ids of the images any container runs or would run,
// stopped ones included.
func UsedImages() (map[string]bool, error) {
	raw, err := dockerDo(http.MethodGet, "/containers/json?all=1", nil)
	if err != nil {
		return nil, err
	}
	var containers []struct {
		ImageID string `json:"ImageID"`
	}
	if err := json.Unmarshal(raw, &containers); err != nil {
		return nil, fmt.Errorf("listing containers: %w", err)
	}
	used := map[string]bool{}
	for _, c := range containers {
		used[c.ImageID] = true
	}
	return used, nil
}

// EnsureImage makes sure the daemon has an image, pulling it if not.
func EnsureImage(ref string) error {
	if _, err := dockerDo(http.MethodGet, "/images/"+url.PathEscape(ref)+"/json", nil); err == nil {
		return nil
	}
	return Pull(ref)
}

// demux splits the daemon's multiplexed stream -- an 8-byte header naming the
// stream and the frame's length, then the frame -- into stdout and stderr,
// until it ends. A nil writer discards its stream.
func demux(r io.Reader, stdout, stderr io.Writer) error {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var header [8]byte
	for {
		if _, err := io.ReadFull(r, header[:]); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		size := int64(binary.BigEndian.Uint32(header[4:]))
		w := stdout
		if header[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, size); err != nil {
			return err
		}
	}
}

// HelperLabel marks a container duva runs to copy a service's files, so one
// left behind by a crash can be found.
const HelperLabel = "duva.snapshot-helper"

// Helper is a one-shot container that runs a command against a service's
// mounts: duva's own image, as root, with no network.
type Helper struct {
	// Cmd is the whole command line, its first word the executable.
	Cmd []string
	// VolumesFrom mounts what these containers mount, where they mount it.
	VolumesFrom []string
	// Binds are added as they are (source:destination[:mode]).
	Binds []string
}

// RunHelper runs a helper to the end and returns what it printed, stdout and
// stderr together, and its exit code. It is removed afterwards, whatever
// happened.
//
// duva's own image, by id, because it is on the host already and has a shell
// and tar; root, because copying a service's files and putting them back
// must keep their owners and modes, which only root can. duva itself stays
// what it runs as.
func RunHelper(h Helper) (string, int, error) {
	if len(h.Cmd) == 0 {
		return "", -1, fmt.Errorf("a helper needs a command")
	}
	self, err := Self()
	if err != nil {
		return "", -1, err
	}
	raw, err := dockerDo(http.MethodGet, "/containers/"+self+"/json", nil)
	if err != nil {
		return "", -1, fmt.Errorf("inspecting this container: %w", err)
	}
	var me struct {
		Image string `json:"Image"`
	}
	if err := json.Unmarshal(raw, &me); err != nil || me.Image == "" {
		return "", -1, fmt.Errorf("reading which image this container runs: %v", err)
	}

	created, err := dockerDo(http.MethodPost, "/containers/create", map[string]any{
		"Image":       me.Image,
		"Entrypoint":  h.Cmd[:1],
		"Cmd":         h.Cmd[1:],
		"User":        "0:0",
		"Labels":      map[string]string{HelperLabel: "true"},
		"Healthcheck": map[string]any{"Test": []string{"NONE"}},
		"HostConfig": map[string]any{
			"VolumesFrom": h.VolumesFrom,
			"Binds":       h.Binds,
			"NetworkMode": "none",
		},
	})
	if err != nil {
		return "", -1, fmt.Errorf("creating a helper: %w", err)
	}
	var c struct {
		ID string `json:"Id"`
	}
	if err := json.Unmarshal(created, &c); err != nil || c.ID == "" {
		return "", -1, fmt.Errorf("creating a helper: no id in %s", strings.TrimSpace(string(created)))
	}
	defer dockerDo(http.MethodDelete, "/containers/"+c.ID+"?force=true", nil)

	if err := Start(c.ID); err != nil {
		return "", -1, fmt.Errorf("starting a helper: %w", err)
	}
	code, err := Wait(c.ID)
	if err != nil {
		return "", -1, err
	}
	logs, err := dockerDo(http.MethodGet, "/containers/"+c.ID+"/logs?stdout=1&stderr=1", nil)
	if err != nil {
		return "", code, fmt.Errorf("reading a helper's output: %w", err)
	}
	var out bytes.Buffer
	if err := demux(bytes.NewReader(logs), &out, &out); err != nil {
		return "", code, fmt.Errorf("reading a helper's output: %w", err)
	}
	return out.String(), code, nil
}

// SelfMount is what this container has mounted at dest, as a bind source the
// daemon understands: a named volume's name, or a host path. "" when nothing
// is mounted there.
func SelfMount(dest string) (string, error) {
	self, err := Self()
	if err != nil {
		return "", err
	}
	raw, err := dockerDo(http.MethodGet, "/containers/"+self+"/json", nil)
	if err != nil {
		return "", fmt.Errorf("inspecting this container: %w", err)
	}
	c, err := parseContainer(raw)
	if err != nil {
		return "", err
	}
	return mountSource(c.Mounts, dest), nil
}

// mountSource is how a helper binds what is mounted at dest.
func mountSource(mounts []Mount, dest string) string {
	for _, m := range mounts {
		if m.Destination != dest {
			continue
		}
		if m.Type == "volume" && m.Name != "" {
			return m.Name
		}
		return m.Source
	}
	return ""
}
