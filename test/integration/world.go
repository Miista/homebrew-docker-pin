package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The parts of a scenario's world that are not the compose file: the duva
// image under test, the registry's certificate, the git repository duva
// commits into, and the images the fixture refers to.

// label marks everything a scenario creates, so a run killed outright can
// still be swept by the next one.
const label = "io.github.miista.docker-pin.integration"

func (s *Scenario) suite() string {
	suite, _, _ := strings.Cut(s.Name, "/")
	return suite
}

// copyCerts puts the package's certificate where this scenario's fixture
// expects it.
func (s *Scenario) copyCerts() {
	s.t.Helper()
	dir := filepath.Join(s.Dir, "certs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.t.Fatal(err)
	}
	if out, err := exec.Command("cp", suiteCerts+"/cert.pem", suiteCerts+"/key.pem", dir).CombinedOutput(); err != nil {
		s.t.Fatalf("copying the certificate: %v: %s", err, out)
	}
}

func trimmed(b []byte) string { return strings.TrimSpace(string(b)) }

// initRepo makes the project a git repository and commits it.
//
// duva commits what it applies and refuses to act on a dirty tree, so "not a
// repository at all" would look like a git failure rather than a clean start.
func (s *Scenario) initRepo() {
	s.t.Helper()
	s.git("init", "-q")
	// Written into .git/config rather than passed per command, because that
	// is what the update stage reads: it refuses to start against a
	// repository with no identity, since the commit at the end of an apply
	// would fail after a container had already been replaced. A real
	// repository has one; one built only from `git -c` does not.
	s.git("config", "user.name", "test")
	s.git("config", "user.email", "test@localhost")
	s.Commit("the scenario as it starts")
}

// git runs a git command in the project.
func (s *Scenario) git(args ...string) string {
	s.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test",
		"-c", "user.email=test@localhost"}, args...)...)
	cmd.Dir = s.Dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		s.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// Commit stages everything and commits it, then waits for git to be quiet.
//
// The wait matters: duva refuses to act on a repository with a locked index,
// and it may be checking while a test commits. Returning only once git has
// finished means a test never leaves the world half-built.
func (s *Scenario) Commit(message string) {
	s.t.Helper()
	s.git("add", "-A")
	// An empty commit is not an error here: a scenario may have nothing to
	// record, and failing would be about git rather than about duva.
	cmd := exec.Command("git", "-c", "user.name=test", "-c", "user.email=test@localhost",
		"commit", "-q", "--allow-empty", "-m", message)
	cmd.Dir = s.Dir
	if out, err := cmd.CombinedOutput(); err != nil {
		s.t.Fatalf("committing: %v\n%s", err, out)
	}
	s.waitForQuietRepo()
}

// waitForQuietRepo blocks until no git process holds the index.
func (s *Scenario) waitForQuietRepo() {
	s.t.Helper()
	lock := filepath.Join(s.Dir, ".git", "index.lock")
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(lock); os.IsNotExist(err) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.t.Fatalf("the repository at %s still holds its index lock", s.Dir)
}

// Log is the subject of the most recent commit.
func (s *Scenario) Log() string {
	return s.git("log", "--oneline", "-1")
}

// Status is what git considers uncommitted. Empty means clean.
func (s *Scenario) Status() string {
	return s.git("status", "--porcelain")
}

// pushDeclaredImages publishes every image the fixture's compose file refers
// to, so the stack can start.
//
// Read from the compose file rather than from a list beside it: the file
// already names them, and a second copy is a thing to keep in step. Only
// these -- what is AVAILABLE to update to is not referenced by any service,
// so it comes from the scenario's updates.
func (s *Scenario) pushDeclaredImages() {
	s.t.Helper()
	for _, ref := range s.declaredImages() {
		repo, tag, _ := strings.Cut(strings.TrimPrefix(ref, registryHost+"/"), ":")
		s.Push(repo, tag)
	}
}

// declaredImages is every image from this suite's registry that the fixture
// refers to, deduplicated.
//
// Asked of compose rather than read out of the yaml: compose resolves
// variables and includes, and knows what an image reference is. Matching them
// by hand would be guessing at a format someone else defines.
//
// Only the ones from the local registry: duva's own image and the receiver
// are built once for the package and are not a scenario's to publish.
func (s *Scenario) declaredImages() []string {
	s.t.Helper()
	out, err := s.compose("config", "--images")
	if err != nil {
		s.t.Fatalf("listing %s's images: %v\n%s", s.Name, err, out)
	}

	var refs []string
	seen := map[string]bool{}
	for _, ref := range strings.Fields(out) {
		if !strings.HasPrefix(ref, registryHost+"/") || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs
}

// Push publishes a runnable image under a tag.
//
// The content is derived from the tag, so two tags never produce the same
// digest by accident: duva compares digests, and identical content would make
// "the container was replaced" indistinguishable from "nothing happened".
//
// Pass content to override that, which is how a moving tag is made to move:
// the tag stays put while what it points at changes, exactly as it does when
// upstream rebuilds.
//
//	s.Push("app", "1.0.1")             // a new tag
//	s.Push("app", "latest", "second")  // the same tag, new digest
func (s *Scenario) Push(repo, tag string, content ...string) {
	s.t.Helper()
	marker := tag
	if len(content) > 0 {
		marker = content[0]
	}
	if repo == updaterRepo {
		s.pushUpdater(tag, marker)
		return
	}
	if strings.HasPrefix(repo, guardedPrefix) {
		s.pushGuarded(repo, tag, marker)
		return
	}
	dir := s.scratch("build")

	main := fmt.Sprintf(`package main

import (
	"fmt"
	"time"
)

func main() {
	for {
		fmt.Println("alive: %s")
		time.Sleep(5 * time.Second)
	}
}
`, marker)
	s.writeFile(filepath.Join(dir, "main.go"), main)
	s.writeFile(filepath.Join(dir, "go.mod"), "module sleeper\n\ngo 1.22\n")
	// FROM scratch with a static binary: nothing is pulled, so the suites
	// work offline, and the container genuinely runs so it can be replaced.
	s.writeFile(filepath.Join(dir, "Dockerfile"),
		"FROM scratch\nCOPY sleeper /sleeper\nCMD [\"/sleeper\"]\n")

	build := exec.Command("go", "build", "-ldflags", "-s -w", "-o", "sleeper", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		s.t.Fatalf("building the test image binary: %v\n%s", err, out)
	}

	ref := fmt.Sprintf("%s/%s:%s", registryHost, repo, tag)

	// Remove any image already under this tag before building.
	//
	// Building leaves the image on the HOST, so a tag from an earlier test --
	// or from a run that was killed before it could clean up -- would still
	// be here. A moving tag would then not move, and content from one test
	// would silently become another's. Removing it first means the build
	// cannot see a stale one, whoever left it.
	_ = exec.Command("docker", "rmi", "-f", ref).Run()

	s.docker("build", "-q", "-t", ref, dir)
	s.docker("push", "-q", ref)
	s.pushed = append(s.pushed, ref)
}

// guardedPrefix marks a repository whose images keep state in /data and
// answer a healthcheck, for the scenarios about verifying an update.
const guardedPrefix = "guarded-"

// pushGuarded publishes an image for a verified service. Its behaviour is the
// words in marker, so a test says what a release does by how it pushes it:
//
//	"unhealthy"  its healthcheck (`/sleeper health`) fails
//	"migrate"    on start it rewrites /data/state.txt and adds /data/extra.txt
//
// Without "migrate" it writes /data/state.txt only when there is none, so the
// previous version started again after a rollback leaves whatever it finds.
func (s *Scenario) pushGuarded(repo, tag, marker string) {
	s.t.Helper()
	dir := s.scratch("guarded")
	main := fmt.Sprintf(`package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

const marker = %q
const version = %q

func has(word string) bool { return strings.Contains(" "+marker+" ", " "+word+" ") }

func main() {
	if len(os.Args) > 1 && os.Args[1] == "health" {
		if has("unhealthy") {
			fmt.Println("this release is broken")
			os.Exit(1)
		}
		os.Exit(0)
	}
	if has("migrate") {
		os.WriteFile("/data/state.txt", []byte("migrated by "+version), 0o644)
		os.WriteFile("/data/extra.txt", []byte("left by "+version), 0o644)
	} else if _, err := os.Stat("/data/state.txt"); err != nil {
		os.WriteFile("/data/state.txt", []byte("written by "+version), 0o644)
	}
	for {
		fmt.Println("alive: " + marker)
		time.Sleep(5 * time.Second)
	}
}
`, marker, tag)
	s.writeFile(filepath.Join(dir, "main.go"), main)
	s.writeFile(filepath.Join(dir, "go.mod"), "module sleeper\n\ngo 1.22\n")
	s.writeFile(filepath.Join(dir, "Dockerfile"),
		"FROM scratch\nCOPY sleeper /sleeper\nCMD [\"/sleeper\"]\n")

	build := exec.Command("go", "build", "-ldflags", "-s -w", "-o", "sleeper", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		s.t.Fatalf("building the guarded image binary: %v\n%s", err, out)
	}
	ref := fmt.Sprintf("%s/%s:%s", registryHost, repo, tag)
	_ = exec.Command("docker", "rmi", "-f", ref).Run()
	s.docker("build", "-q", "-t", ref, dir)
	s.docker("push", "-q", ref)
	s.pushed = append(s.pushed, ref)
}

// updaterRepo is the repository a fixture runs the updater from when the
// updater is the service under test.
const updaterRepo = "duva-update"

// pushUpdater publishes the updater the suite built, under a tag.
//
// The real image, because a sleeper would be replaced and then never answer
// the queue again. A file per tag, so two tags are two digests: identical
// content would make the update indistinguishable from nothing happening.
//
// A file, not a label. A build that only changes metadata keeps the base
// image's creation time, and the watcher dates a tag by it -- so the tag reads
// as published when the suite built its images, before the watcher's cutoff,
// and is never found. A layer is stamped with when it was built. Uncached for
// the same reason: a cache hit brings back an earlier run's time.
func (s *Scenario) pushUpdater(tag, marker string) {
	s.t.Helper()
	dir := s.scratch("updater")
	s.writeFile(filepath.Join(dir, "marker"), marker)
	s.writeFile(filepath.Join(dir, "Dockerfile"),
		fmt.Sprintf("FROM %s\nCOPY marker /duva-integration-marker\n", s.updaterImage()))

	ref := fmt.Sprintf("%s/%s:%s", registryHost, updaterRepo, tag)
	_ = exec.Command("docker", "rmi", "-f", ref).Run()
	s.docker("build", "-q", "--no-cache", "-t", ref, dir)
	s.docker("push", "-q", ref)
	s.pushed = append(s.pushed, ref)
}

// updaterImage is the image the suite built that this scenario's updater
// runs: v5's one image, or v4's updater.
func (s *Scenario) updaterImage() string {
	if s.suite() == "duva-v5" {
		return v5Image
	}
	return updateImage
}

// PushUnrunnable publishes an image that exists but cannot start: FROM
// scratch with no command. For testing what duva does when a container
// refuses the image it was just pinned to.
func (s *Scenario) PushUnrunnable(repo, tag string) {
	s.t.Helper()
	dir := s.scratch("broken")
	s.writeFile(filepath.Join(dir, "marker"), repo+":"+tag)
	s.writeFile(filepath.Join(dir, "Dockerfile"), "FROM scratch\nCOPY marker /marker\n")

	ref := fmt.Sprintf("%s/%s:%s", registryHost, repo, tag)

	// Remove any image already under this tag before building.
	//
	// Building leaves the image on the HOST, so a tag from an earlier test --
	// or from a run that was killed before it could clean up -- would still
	// be here. A moving tag would then not move, and content from one test
	// would silently become another's. Removing it first means the build
	// cannot see a stale one, whoever left it.
	_ = exec.Command("docker", "rmi", "-f", ref).Run()

	s.docker("build", "-q", "-t", ref, dir)
	s.docker("push", "-q", ref)
	s.pushed = append(s.pushed, ref)
}

// scratch is a directory for the harness's own working files -- image build
// contexts, mostly.
//
// Outside the project, because the project is a git repository that duva
// refuses to act on when it is dirty: a build context left inside would look
// like a half-applied change.
func (s *Scenario) scratch(name string) string {
	dir := filepath.Join(s.root, "testbed-scratch", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { os.RemoveAll(filepath.Join(s.root, "testbed-scratch")) })
	return dir
}

func (s *Scenario) writeFile(path, content string) {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		s.t.Fatal(err)
	}
}
