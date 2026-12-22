package integration

import (
	"reflect"
	"testing"
)

// Only a bind to /data is a state directory to create: not a label whose
// value is /data, and not a named volume mounted there. Short and long
// syntax both count, in the order the services name them.
func TestOnlyABindToDataIsAStateDirectory(t *testing.T) {
	compose := `
services:
  app:
    image: localhost:5555/guarded-app:1.0.0
    volumes:
      - guarded-data:/data
    labels:
      duva.snapshot.files: /data
  duva:
    image: duva:integration
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ./data:/data
  agent:
    image: duva:integration
    volumes:
      - type: bind
        source: ./agent-data
        target: /data
      - type: volume
        source: agent-cache
        target: /data
volumes:
  guarded-data:
  agent-cache:
`
	got := dataBinds([]byte(compose))
	want := []string{"data", "agent-data"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("state directories = %v, want %v", got, want)
	}
}

// A file with no bind to /data has none, and stateDirs falls back to "data".
func TestNoBindToDataIsNoStateDirectory(t *testing.T) {
	if got := dataBinds([]byte("services:\n  app:\n    image: x\n    labels:\n      a: /data\n")); len(got) != 0 {
		t.Errorf("state directories = %v, want none", got)
	}
}
