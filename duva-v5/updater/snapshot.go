package updater

import (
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
//	    cmd/            what duva.snapshot.cmd wrote to /snapshot
//
// Written under .partial-<UTC time> and renamed once whole, so an
// interrupted one is never taken for a complete one; leftover partials are
// removed when duva starts. Named after the old digest, because the data
// belongs to the version that wrote it. Deleted once the update completes or
// is rolled back; kept only when a rollback failed.
//
// Everything is taken while the service is stopped, and put back before it
// starts, by helper containers that mount what it mounts: duva does the
// copying for files, and runs the operator's commands for the rest. What a
// command does is the operator's; duva guarantees when and where it runs.

// snapshotsDir is where the snapshot directory is mounted in duva's
// container, and in every helper's that copies files.
const snapshotsDir = "/snapshots"

const (
	archiveName  = "files.tar.gz"
	manifestName = "manifest.json"
	partialMark  = ".partial-"
	stampLayout  = "20060102T150405Z"
)

type snapshot struct {
	v    *Verify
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
	Command    *manifestCommand  `json:"command,omitempty"`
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

type manifestCommand struct {
	Take    string `json:"take"`
	Restore string `json:"restore"`
	// Image is the duva image they ran in, by id.
	Image string `json:"image,omitempty"`
	// Dir is where what the snapshot command wrote is, under the snapshot;
	// the commands saw it as /snapshot. Files and Size are what take left
	// there: entries (directories included) and their total bytes.
	Dir   string `json:"dir"`
	Files int    `json:"files"`
	Size  int64  `json:"size_bytes"`
}

// tally counts what is under dir, directories included, and the bytes of
// the files.
func tally(dir string) (n int, size int64, err error) {
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == dir {
			return nil
		}
		n++
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return n, size, err
}

// newSnapshot starts one: its partial directory, and the manifest so far.
func newSnapshot(v *Verify, bind string, req update.Request, c dockerapi.Container, p *plan, out pin.Outcome, sizes map[string]int64) (*snapshot, error) {
	project := c.Project
	if project == "" {
		project = "_"
	}
	stamp := v.now().UTC().Format(stampLayout)
	s := &snapshot{
		v:    v,
		root: v.Snapshots,
		bind: bind,
		rel:  filepath.Join(project, req.Service, partialMark+stamp),
	}
	if err := os.MkdirAll(s.dir(), 0o755); err != nil {
		return nil, err
	}
	labels := map[string]string{}
	for _, k := range []string{labelSnapshotFiles, labelSnapshotTake, labelSnapshotRestore, labelVerifyWindow} {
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
	if p.snapshotCmd != "" {
		if err := os.MkdirAll(filepath.Join(s.dir(), cmdDir), 0o755); err != nil {
			return nil, err
		}
		mc := &manifestCommand{Take: p.snapshotCmd, Restore: p.restoreCmd, Dir: cmdDir}
		if v.HelperImage != nil {
			mc.Image, _ = v.HelperImage()
		}
		s.m.Command = mc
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

// command runs a snapshot or restore command in a helper over the container
// id's mounts, with the snapshot's cmd/ at /snapshot.
func (s *snapshot) command(v *Verify, id, command string) error {
	return v.Command(id, command, s.bind, filepath.Join(s.rel, cmdDir))
}

// finish copies the stopped container's files, or runs the take command (a
// service uses one), writes the manifest, and renames the snapshot to its
// final name.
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
	if p.snapshotCmd != "" {
		if err := s.command(v, c.ID, p.snapshotCmd); err != nil {
			return fmt.Errorf("%s: %w", labelSnapshotTake, err)
		}
		// What take left in /snapshot is the snapshot. Nothing there is a
		// command that succeeded at doing nothing, which restores nothing.
		files, size, err := tally(filepath.Join(s.dir(), cmdDir))
		if err != nil {
			return fmt.Errorf("reading what %s left in %s: %w", labelSnapshotTake, cmdMount, err)
		}
		if files == 0 {
			return fmt.Errorf("%s exited 0 but left nothing in %s, so there is nothing to restore", labelSnapshotTake, cmdMount)
		}
		s.m.Command.Files, s.m.Command.Size = files, size
		s.m.Restore = append(s.m.Restore,
			"command: with "+c.Name+" stopped, run `sh -c '"+p.restoreCmd+"'` as root in the duva image"+
				", started with --volumes-from "+c.Name+" and this snapshot's "+cmdDir+"/ mounted at "+cmdMount)
	}
	raw, err := json.MarshalIndent(s.m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.dir(), manifestName), append(raw, '\n'), 0o644); err != nil {
		return err
	}
	short := strings.TrimPrefix(s.m.From.Digest, "sha256:")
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

// restoreFiles puts the archive back over the mounts of the container id:
// the previous version, created and not yet started.
func (s *snapshot) restoreFiles(v *Verify, id string, p *plan) error {
	return v.Restore(id, p.files, s.bind, filepath.Join(s.rel, archiveName))
}

// discard drops a snapshot that is not going to be used. Nil does nothing.
func (s *snapshot) discard() { _ = s.remove() }

// remove deletes the snapshot. Nil does nothing. What a command wrote as
// root this process may not be allowed to delete, so that is left to a
// helper.
func (s *snapshot) remove() error {
	if s == nil {
		return nil
	}
	err := os.RemoveAll(s.dir())
	if err != nil && s.v != nil && s.v.Purge != nil {
		err = s.v.Purge(s.bind, s.rel)
	}
	return err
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
// writing, with purge for what this process cannot delete (nil: none).
// Nothing mounted at root is nothing to do.
func removePartials(root string, purge func(rel string) error) []string {
	matches, _ := filepath.Glob(filepath.Join(root, "*", "*", partialMark+"*"))
	var removed []string
	for _, m := range matches {
		err := os.RemoveAll(m)
		if err != nil && purge != nil {
			if rel, rerr := filepath.Rel(root, m); rerr == nil {
				err = purge(rel)
			}
		}
		if err == nil {
			removed = append(removed, m)
		}
	}
	return removed
}

// --- the real thing ---------------------------------------------------------

// realVerify verifies through the daemon, and copies files and runs commands
// through helper containers over the service's mounts, as root.
var realVerify = Verify{
	Inspect:     dockerapi.Inspect,
	Stop:        dockerapi.Stop,
	Remove:      dockerapi.Remove,
	Start:       dockerapi.Start,
	Create:      dockerapi.Create,
	State:       dockerapi.ContainerState,
	EnsureImage: dockerapi.EnsureImage,
	HelperImage: dockerapi.HelperImage,
	Command:     runCommand,

	Snapshots:     snapshotsDir,
	SnapshotsBind: func() (string, error) { return dockerapi.SelfMount(snapshotsDir) },
	Free:          freeSpace,
	Measure:       measure,
	Archive:       archive,
	Restore:       restore,
	Purge:         purge,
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
		return out, fmt.Errorf("%s exited %d: %s", strings.Join(h.Cmd[:1], " "), code, tail(out))
	}
	return out, nil
}

// snapshotMount mounts rel, under the snapshot directory, at target: by path
// when the directory is a host path, or as a subpath of a named volume.
func snapshotMount(h *dockerapi.Helper, bind, rel, target string) {
	if strings.HasPrefix(bind, "/") {
		h.Binds = append(h.Binds, filepath.Join(bind, rel)+":"+target)
		return
	}
	h.Mounts = append(h.Mounts, map[string]any{
		"Type": "volume", "Source": bind, "Target": target,
		"VolumeOptions": map[string]any{"Subpath": rel},
	})
}

// runCommand runs a label's command line through `sh -c` in a helper made
// from duva's own image.
func runCommand(id, command, bind, rel string) error {
	h := dockerapi.Helper{Cmd: []string{"sh", "-c", command},
		VolumesFrom: []string{id}, Timeout: commandTimeout}
	snapshotMount(&h, bind, rel, cmdMount)
	_, err := runHelper(h)
	return err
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
	h := dockerapi.Helper{Cmd: cmd, VolumesFrom: []string{id}}
	snapshotMount(&h, bind, "", snapshotsDir)
	_, err := runHelper(h)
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

// restore puts the archive back over the mounts of the container id, which
// was created from the old configuration and not started.
func restore(id string, paths []string, bind, rel string) error {
	cmd := append([]string{"sh", "-c", restoreScript, "restore", filepath.Join(snapshotsDir, rel)}, paths...)
	h := dockerapi.Helper{Cmd: cmd, VolumesFrom: []string{id}}
	snapshotMount(&h, bind, "", snapshotsDir)
	_, err := runHelper(h)
	return err
}

// purge removes a snapshot as root, for what a command left that duva may
// not delete.
func purge(bind, rel string) error {
	h := dockerapi.Helper{Cmd: []string{"rm", "-rf", filepath.Join(snapshotsDir, rel)}}
	snapshotMount(&h, bind, "", snapshotsDir)
	_, err := runHelper(h)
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
