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

// A container that is gone cannot be named in VolumesFrom, so a restore
// mounts what it had by name and path.
func TestBindsRemountWhatAContainerHad(t *testing.T) {
	got := Binds([]Mount{
		{Type: "volume", Name: "relay-data", Source: "/var/lib/docker/volumes/relay-data/_data", Destination: "/data"},
		{Type: "bind", Source: "/srv/app/config", Destination: "/config"},
		{Type: "tmpfs", Destination: "/tmp"},
	})
	want := []string{"relay-data:/data", "/srv/app/config:/config"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("binds = %v, want %v", got, want)
	}
	if got := mountSource([]Mount{{Type: "bind", Source: "/srv/snapshots", Destination: "/snapshots"}}, "/snapshots"); got != "/srv/snapshots" {
		t.Errorf("source = %q", got)
	}
	if got := mountSource(nil, "/snapshots"); got != "" {
		t.Errorf("source = %q, want none", got)
	}
}
