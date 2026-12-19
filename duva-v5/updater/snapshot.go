package updater

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Miista/homebrew-docker-pin/compose"
	"github.com/Miista/homebrew-docker-pin/dockerapi"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/update"
	"github.com/Miista/homebrew-docker-pin/internal/pin"
)

// A snapshot is the state a service declares, kept for one update:
//
//	/snapshots/<project>/<service>/<UTC time>-<old digest, 12>/
//	    manifest.json   enough to restore by hand, without duva
//	    files.tar.gz    duva.snapshot.files, gzip (busybox tar has it)
//	    cmd.out         duva.snapshot.cmd's stdout
//
// Written under .partial-<UTC time> and renamed once whole, so an
// interrupted one is never taken for a complete one; leftover partials are
// removed when duva starts. Named after the old digest, because the data
// belongs to the version that wrote it. Deleted once the update completes or
// is rolled back; kept only when a rollback failed.

// snapshotsDir is where the snapshot directory is mounted in duva's
// container, and in every helper's.
const snapshotsDir = "/snapshots"

const (
	archiveName  = "files.tar.gz"
	dumpName     = "cmd.out"
	manifestName = "manifest.json"
	partialMark  = ".partial-"
	stampLayout  = "20060102T150405Z"
)

type snapshot struct {
	root string // the snapshot directory, in this process
	bind string // the snapshot directory, as a helper binds it
	rel  string // this snapshot, under root: <project>/<service>/<name>
	m    manifest
}

// manifest is what a person needs to restore a snapshot by hand.
type manifest struct {
	Project    string            `json:"project"`
	Service    string            `json:"service"`
	Container  string            `json:"container"`
	TakenAt    string            `json:"taken_at"`
	From       manifestImage     `json:"from"`
	To         manifestImage     `json:"to"`
	Labels     map[string]string `json:"labels"`
	Files      []manifestFile    `json:"files,omitempty"`
	Archive    string            `json:"archive,omitempty"`
	ArchiveSHA string            `json:"archive_sha256,omitempty"`
	Dump       string            `json:"cmd_output,omitempty"`
	DumpSHA    string            `json:"cmd_output_sha256,omitempty"`
	Restore    []string          `json:"how_to_restore"`
}

type manifestImage struct {
	Image  string `json:"image"`
	Digest string `json:"digest"`
}

type manifestFile struct {
	Path   string `json:"path"`
	Source string `json:"host_source"`
	Volume string `json:"volume,omitempty"`
	Size   int64  `json:"size_bytes"`
}

// newSnapshot starts one: its partial directory, and the manifest so far.
func newSnapshot(v *Verify, bind string, req update.Request, c dockerapi.Container, p *plan, out pin.Outcome, sizes map[string]int64) (*snapshot, error) {
	project := c.Project
	if project == "" {
		project = "_"
	}
	stamp := v.now().UTC().Format(stampLayout)
	s := &snapshot{
		root: v.Snapshots,
		bind: bind,
		rel:  filepath.Join(project, req.Service, partialMark+stamp),
	}
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for _, k := range []string{labelSnapshotFiles, labelSnapshotCmd, labelRestoreCmd, labelVerifyWindow} {
		if val := c.Labels[k]; val != "" {
			labels[k] = val
		}
	}
	s.m = manifest{
		Project:   c.Project,
		Service:   req.Service,
		Container: c.Name,
		TakenAt:   stamp,
		From:      manifestImage{Image: out.OldRaw, Digest: compose.DigestOf(out.OldRaw)},
		To:        manifestImage{Image: out.NewRaw, Digest: out.Digest},
		Labels:    labels,
	}
	for _, f := range p.files {
		mf := manifestFile{Path: f, Size: sizes[f]}
		if m := mountOf(c.Mounts, f); m != nil {
			mf.Source = m.Source + strings.TrimPrefix(f, m.Destination)
			if m.Type == "volume" {
				mf.Volume = m.Name
			}
		}
		s.m.Files = append(s.m.Files, mf)
	}
	return s, nil
}

func (s *snapshot) dir() string { return filepath.Join(s.root, s.rel) }

// hostPath is where a person finds the snapshot on the host.
func (s *snapshot) hostPath() string {
	if strings.HasPrefix(s.bind, "/") {
		return filepath.Join(s.bind, s.rel)
	}
	return fmt.Sprintf("%s in the volume %s", filepath.Join("/", s.rel), s.bind)
}

// dump runs the snapshot command in the running container, its stdout to
// cmd.out.
func (s *snapshot) dump(v *Verify, id, command string) error {
	f, err := os.Create(filepath.Join(s.dir(), dumpName))
	if err != nil {
		return err
	}
	if err := v.Exec(id, command, nil, f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	s.m.Dump = dumpName
	return nil
}

// finish copies the files of the stopped container, writes the manifest, and
// renames the snapshot to its final name.
func (s *snapshot) finish(v *Verify, c dockerapi.Container, p *plan) error {
	if len(p.files) > 0 {
		if err := v.Archive(c.ID, p.files, s.bind, filepath.Join(s.rel, archiveName)); err != nil {
			return err
		}
		sum, err := sha256File(filepath.Join(s.dir(), archiveName))
		if err != nil {
			return fmt.Errorf("reading the archive: %w", err)
		}
		s.m.Archive, s.m.ArchiveSHA = archiveName, sum
		s.m.Restore = append(s.m.Restore,
			"files: with "+c.Name+" stopped, empty each listed path and extract "+archiveName+
				" as root at / over the same mounts, e.g. `tar -xzpf "+archiveName+" -C /` in a container started with --volumes-from "+c.Name)
	}
	if s.m.Dump != "" {
		sum, err := sha256File(filepath.Join(s.dir(), dumpName))
		if err != nil {
			return fmt.Errorf("reading the dump: %w", err)
		}
		s.m.DumpSHA = sum
		s.m.Restore = append(s.m.Restore,
			"command: with "+c.Name+" running the previous image, `docker exec -i "+c.Name+" sh -c '"+p.restoreCmd+"' < "+dumpName+"`")
	}
	raw, err := json.MarshalIndent(s.m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.dir(), manifestName), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	from := s.m.From.Digest
	short := strings.TrimPrefix(from, "sha256:")
	if len(short) > 12 {
		short = short[:12]
	}
	if short == "" {
		short = "unpinned"
	}
	final := filepath.Join(filepath.Dir(s.rel), s.m.TakenAt+"-"+short)
	if err := os.Rename(s.dir(), filepath.Join(s.root, final)); err != nil {
		return err
	}
	s.rel = final
	return nil
}

// restoreFiles puts the archive back over the old container's mounts.
func (s *snapshot) restoreFiles(v *Verify, c dockerapi.Container, p *plan) error {
	return v.Restore(c, p.files, s.bind, filepath.Join(s.rel, archiveName))
}

// load feeds cmd.out to the restore command in the running container.
func (s *snapshot) load(v *Verify, id, command string) error {
	f, err := os.Open(filepath.Join(s.dir(), dumpName))
	if err != nil {
		return err
	}
	defer f.Close()
	return v.Exec(id, command, f, io.Discard)
}

// discard drops a snapshot that is not going to be used. Nil does nothing.
func (s *snapshot) discard() { _ = s.remove() }

// remove deletes the snapshot. Nil does nothing.
func (s *snapshot) remove() error {
	if s == nil {
		return nil
	}
	return os.RemoveAll(s.dir())
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// removePartials removes snapshots a previous run was interrupted while
// writing. Nothing mounted at root is nothing to do.
func removePartials(root string) []string {
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*", partialMark+"*"))
	var removed []string
	for _, m := range matches {
		if os.RemoveAll(m) == nil {
			removed = append(removed, m)
		}
	}
	return removed
}

// --- the real thing ---------------------------------------------------------

// realVerify verifies through the daemon, and copies files through a helper
// container: duva's own image, as root, over the service's mounts.
var realVerify = Verify{
	Inspect:     dockerapi.Inspect,
	Stop:        dockerapi.Stop,
	Remove:      dockerapi.Remove,
	Start:       dockerapi.Start,
	Create:      dockerapi.Create,
	State:       dockerapi.ContainerState,
	EnsureImage: dockerapi.EnsureImage,
	Exec:        execShell,

	Snapshots:     snapshotsDir,
	SnapshotsBind: func() (string, error) { return dockerapi.SelfMount(snapshotsDir) },
	Free:          freeSpace,
	Measure:       measure,
	Archive:       archive,
	Restore:       restore,
}

// execShell runs a label's command line through the container's shell.
func execShell(id, command string, stdin io.Reader, stdout io.Writer) error {
	var stderr bytes.Buffer
	code, err := dockerapi.Exec(id, []string{"sh", "-c", command}, stdin, stdout, &stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("exited %d: %s", code, tail(stderr.String()))
	}
	return nil
}

func freeSpace(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

func runHelper(h dockerapi.Helper) (string, error) {
	out, code, err := dockerapi.RunHelper(h)
	if err != nil {
		return out, err
	}
	if code != 0 {
		return out, fmt.Errorf("%s exited %d: %s", h.Cmd[0], code, tail(out))
	}
	return out, nil
}

// measure is each path's size, read by `du` over the container's mounts.
func measure(id string, paths []string) (map[string]int64, error) {
	out, err := runHelper(dockerapi.Helper{Cmd: append([]string{"du", "-sk"}, paths...), VolumesFrom: []string{id}})
	if err != nil {
		return nil, err
	}
	sizes := map[string]int64{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseInt(f[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("reading du's output %q", line)
		}
		sizes[strings.Join(f[1:], " ")] = kb * 1024
	}
	return sizes, nil
}

// archive writes a tar of the paths, taken over the stopped container's
// mounts, into the snapshot directory.
func archive(id string, paths []string, bind, rel string) error {
	cmd := []string{"tar", "-czf", filepath.Join(snapshotsDir, rel), "-C", "/"}
	for _, p := range paths {
		cmd = append(cmd, strings.TrimPrefix(p, "/"))
	}
	_, err := runHelper(dockerapi.Helper{Cmd: cmd, VolumesFrom: []string{id},
		Binds: []string{bind + ":" + snapshotsDir}})
	return err
}

// restoreScript empties each listed path -- whole, so nothing the new version
// left there survives, a SQLite -wal beside a restored database above all --
// and extracts the archive over them, owners and modes kept.
const restoreScript = `set -e
archive="$1"; shift
for p in "$@"; do
  if [ -d "$p" ]; then
    find "$p" -mindepth 1 -maxdepth 1 -exec rm -rf {} +
  else
    rm -f "$p"
  fi
done
tar -xzpf "$archive" -C /`

// restore puts the archive back, over the mounts the old container had.
// VolumesFrom cannot name a container that is gone, so they are bound by
// name and path from its saved configuration.
func restore(c dockerapi.Container, paths []string, bind, rel string) error {
	cmd := append([]string{"sh", "-c", restoreScript, "restore", filepath.Join(snapshotsDir, rel)}, paths...)
	binds := append(dockerapi.Binds(c.Mounts), bind+":"+snapshotsDir+":ro")
	_, err := runHelper(dockerapi.Helper{Cmd: cmd, Binds: binds})
	return err
}

// tail is the end of some output, on one line: what is worth a reason.
func tail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = "…" + s[len(s)-300:]
	}
	return s
}
