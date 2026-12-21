package dockerapi

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"
	"time"
)

// A healthcheck that leaves a field out runs on the daemon's default, so the
// verification's deadlines are computed from the same numbers.
func TestAHealthcheckGetsTheDaemonsDefaults(t *testing.T) {
	c, err := parseContainer([]byte(`{"Id":"abc","Name":"/app","Image":"sha256:img","Config":{"Image":"app:1@sha256:x",
		"Labels":{"com.docker.compose.project":"media"},
		"Healthcheck":{"Test":["CMD","true"],"StartPeriod":60000000000}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "app" || c.Project != "media" || c.Image != "app:1@sha256:x" || c.ImageID != "sha256:img" {
		t.Errorf("container = %+v", c)
	}
	want := &Healthcheck{Test: []string{"CMD", "true"}, Interval: 30 * time.Second,
		Timeout: 30 * time.Second, StartPeriod: time.Minute, Retries: 3}
	if !reflect.DeepEqual(c.Health, want) {
		t.Errorf("health = %+v, want %+v", c.Health, want)
	}
}

// `healthcheck: disable` is a healthcheck of NONE, which is none.
func TestAHealthcheckOfNoneIsNone(t *testing.T) {
	for _, raw := range []string{
		`{"Config":{"Healthcheck":{"Test":["NONE"]}}}`,
		`{"Config":{}}`,
	} {
		c, err := parseContainer([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if c.Health != nil {
			t.Errorf("%s: health = %+v, want none", raw, c.Health)
		}
	}
}

func TestStateReadsHealthAndRestarts(t *testing.T) {
	st, err := parseState([]byte(`{"RestartCount":2,"Image":"sha256:new","State":{"Running":true,"StartedAt":"t1",
		"Health":{"Status":"unhealthy","Log":[{"Output":"old"},{"Output":"  connection refused\n"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := State{Running: true, Health: "unhealthy", HealthOutput: "connection refused", RestartCount: 2, StartedAt: "t1", ImageID: "sha256:new"}
	if st != want {
		t.Errorf("state = %+v, want %+v", st, want)
	}
}

func frame(stream byte, s string) []byte {
	h := make([]byte, 8)
	h[0] = stream
	binary.BigEndian.PutUint32(h[4:], uint32(len(s)))
	return append(h, s...)
}

// A dump is stdout, byte for byte: a frame of stderr mixed into it would
// corrupt the snapshot.
func TestDemuxKeepsTheStreamsApart(t *testing.T) {
	var in bytes.Buffer
	in.Write(frame(1, "PGDMP"))
	in.Write(frame(2, "warning: something"))
	in.Write(frame(1, "\x00\x01rest"))
	var out, errs bytes.Buffer
	if err := demux(&in, &out, &errs); err != nil {
		t.Fatal(err)
	}
	if out.String() != "PGDMP\x00\x01rest" || errs.String() != "warning: something" {
		t.Errorf("stdout %q, stderr %q", out.String(), errs.String())
	}
}

// A repository's images are found by tag or by digest alone, and a
// repository that only shares a prefix, or sits on another registry, is
// not the same one.
func TestARepositorysImagesAreFoundByTagOrDigest(t *testing.T) {
	got := imagesOf("localhost:5555/app", []imageSummary{
		{ID: "tagged", RepoTags: []string{"localhost:5555/app:1.0.0"}},
		{ID: "digest-only", RepoDigests: []string{"localhost:5555/app@sha256:abc"}},
		{ID: "two-tags", RepoTags: []string{"localhost:5555/app:1.0.1", "localhost:5555/app:latest"}},
		{ID: "prefix", RepoTags: []string{"localhost:5555/app-db:1.0.0"}},
		{ID: "elsewhere", RepoTags: []string{"ghcr.io/x/app:1.0.0"}},
		{ID: "untagged"},
	})
	want := []string{"tagged", "digest-only", "two-tags"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("images = %v, want %v", got, want)
	}
}

// A Docker Hub repository has several spellings, and the compose file and
// the daemon need not use the same one: docker.io/happierdev/relay-server in
// compose is listed as happierdev/relay-server. Every other registry is
// written with its host, the same on both sides, and left as it is.
func TestADockerHubRepositoryIsOneRepositoryHoweverItIsWritten(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/happierdev/relay-server":            "happierdev/relay-server",
		"index.docker.io/happierdev/relay-server":      "happierdev/relay-server",
		"registry-1.docker.io/happierdev/relay-server": "happierdev/relay-server",
		"happierdev/relay-server":                      "happierdev/relay-server",
		"docker.io/library/nginx":                      "nginx",
		"library/nginx":                                "nginx",
		"nginx":                                        "nginx",
		"ghcr.io/miista/duva":                          "ghcr.io/miista/duva",
		"lscr.io/linuxserver/sonarr":                   "lscr.io/linuxserver/sonarr",
		"registry.guldmund.dk/reaparr":                 "registry.guldmund.dk/reaparr",
		"localhost:5000/app":                           "localhost:5000/app",
		"localhost/library/app":                        "localhost/library/app",
	} {
		if got := hubRepo(in); got != want {
			t.Errorf("hubRepo(%q) = %q, want %q", in, got, want)
		}
	}
}

// The sweep finds a Hub image the compose file writes in full, by tag or by
// digest alone, and nothing that only shares a prefix with it.
func TestAHubRepositoryWrittenInFullFindsItsImages(t *testing.T) {
	images := []imageSummary{
		{ID: "tagged", RepoTags: []string{"happierdev/relay-server:1.4.0"}},
		{ID: "digest-only", RepoDigests: []string{"happierdev/relay-server@sha256:abc"}},
		{ID: "prefix", RepoTags: []string{"happierdev/relay-server-ui:1.0.0"}},
		{ID: "official", RepoTags: []string{"nginx:1.27"}},
		{ID: "elsewhere", RepoTags: []string{"ghcr.io/happierdev/relay-server:1.4.0"}},
	}
	if got, want := imagesOf("docker.io/happierdev/relay-server", images), []string{"tagged", "digest-only"}; !reflect.DeepEqual(got, want) {
		t.Errorf("images = %v, want %v", got, want)
	}
	if got, want := imagesOf("docker.io/library/nginx", images), []string{"official"}; !reflect.DeepEqual(got, want) {
		t.Errorf("images = %v, want %v", got, want)
	}
}

// A helper binds duva's /snapshots the way duva has it: a named volume by
// its name, a bind by its host path.
func TestTheSnapshotsMountIsBoundAsDuvaHasIt(t *testing.T) {
	if got := mountSource([]Mount{{Type: "volume", Name: "duva-snapshots", Source: "/var/lib/docker/volumes/duva-snapshots/_data", Destination: "/snapshots"}}, "/snapshots"); got != "duva-snapshots" {
		t.Errorf("source = %q, want the volume's name", got)
	}
	if got := mountSource([]Mount{{Type: "bind", Source: "/srv/snapshots", Destination: "/snapshots"}}, "/snapshots"); got != "/srv/snapshots" {
		t.Errorf("source = %q", got)
	}
	if got := mountSource(nil, "/snapshots"); got != "" {
		t.Errorf("source = %q, want none", got)
	}
}
