package gate

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog"

	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/queue"
	"github.com/Miista/homebrew-docker-pin/duva-v5/internal/settings"
)

// ntfy publishes a line to a topic when something is waiting for approval.
//
// Configured the way diun is on these hosts -- an endpoint, a topic and a
// token, all from the environment -- because that is the notifier already set
// up here and a second convention would be one more thing to remember. The
// token is NTFY_TOKEN, the name the shared .ntfy.env already uses, so the
// queue joins that file rather than carrying a second copy of one secret.
//
// It is deliberately thin. A queue that could not tell anyone still decided
// correctly, so nothing here can change what the watcher is told or what the
// queue holds: a failure is logged and dropped.
type ntfy struct {
	endpoint string
	topic    string
	token    string
	// clickURL, when set, is where the notification's button goes. The
	// queue has no notion of its own public address -- it serves an API,
	// and the UI it would point at is a different container -- so this is
	// given rather than derived.
	clickURL string
	client   *http.Client
	log      zerolog.Logger
}

// newNtfy reads the configuration, returning nil when no endpoint is set.
//
// Nil means nobody is notified, which is a legitimate way to run a queue and
// the default: this host had no notifier before and must not gain one by
// upgrading.
func newNtfy(log zerolog.Logger) (*ntfy, error) {
	var endpoint, topic, token, click string
	for _, s := range []struct {
		key string
		to  *string
	}{{settings.NtfyEndpoint, &endpoint}, {settings.NtfyTopic, &topic}, {settings.NtfyToken, &token}, {settings.NtfyClick, &click}} {
		v, err := settings.String(s.key, "")
		if err != nil {
			return nil, err
		}
		*s.to = v
	}
	endpoint = strings.TrimSuffix(endpoint, "/")
	if endpoint == "" {
		return nil, nil
	}
	if topic == "" {
		// An endpoint with no topic is a half-configuration, and publishing
		// to a guessed topic would be worse than saying so.
		log.Warn().Msgf("%s is set but %s is not, so nothing will be notified",
			settings.EnvVar(settings.NtfyEndpoint), settings.EnvVar(settings.NtfyTopic))
		return nil, nil
	}
	n := &ntfy{
		endpoint: endpoint,
		topic:    topic,
		token:    token,
		clickURL: click,
		// Short: a notification nobody is waiting on must not hold a
		// watcher's request open.
		client: &http.Client{Timeout: 10 * time.Second},
		log:    log,
	}
	log.Info().Msgf("notifying %s on topic %q", endpoint, topic)
	return n, nil
}

// What a notification is about.
//
// Only two of the three things that can happen are announced. A successful
// auto-apply is not: it is the policy working exactly as configured, and a
// notification per routine patch is how a topic becomes something nobody
// reads. The two that are announced both want a person: one to decide, one to
// look at a host that may be left mid-change.
type kind int

const (
	// queued: waiting for approval.
	queued kind = iota
	// failedApply: policy said apply, and it did not finish.
	failedApply
	// rolledBack: it was applied, failed its verification, and was undone;
	// the release is now blocked.
	rolledBack
	// held: nothing was done, for a reason a person must fix.
	held
)

// announce publishes one entry. Never fatal, never blocking the decision.
//
// reason is the failure's, and empty for anything else.
func (n *ntfy) announce(host string, e queue.Entry, k kind, reason string) {
	title, body := message(host, e, k, reason)

	req, err := http.NewRequest(http.MethodPost, n.endpoint+"/"+n.topic, bytes.NewBufferString(body))
	if err != nil {
		n.log.Warn().Msgf("could not build a notification for %s: %v", e.Service, err)
		return
	}
	req.Header.Set("Title", title)
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	// A glance at a list of notifications should separate the two without
	// reading them.
	switch k {
	case failedApply:
		// rotating_light is 🚨. ntfy maps tags to emoji by name, so these are
		// the shortcodes, not the characters.
		req.Header.Set("Tags", "rotating_light")
		// The one case worth interrupting someone: policy changed a host and
		// did not finish, so the container may be down and the repository
		// dirty. Waiting for approval is not urgent -- it is waiting.
		req.Header.Set("Priority", "high")
	case rolledBack:
		// The service is back on what it ran, so nothing is down -- but a
		// release failed on this host and was blocked, which is news.
		req.Header.Set("Tags", "leftwards_arrow_with_hook")
		req.Header.Set("Priority", "high")
	case held:
		req.Header.Set("Tags", "warning")
	default:
		// package is 📦, the same icon diun uses for an available update.
		req.Header.Set("Tags", "package")
	}
	if n.clickURL != "" {
		// A button, not Click. Click makes the whole notification a link, so
		// tapping it anywhere -- including just to read it -- opens the UI.
		// An action is a thing you press on purpose.
		req.Header.Set("Actions", viewAction("Open duva", n.clickURL))
	}

	res, err := n.client.Do(req)
	if err != nil {
		n.log.Warn().Msgf("could not notify about %s: %v", e.Service, err)
		return
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		n.log.Warn().Msgf("notifying about %s was refused with %s", e.Service, res.Status)
	}
}

// viewAction is an ntfy action button that opens a URL.
//
// The URL is quoted because the header separates fields on commas, and a query
// string is entitled to contain one. Any double quote in it is dropped rather
// than escaped: the header format has no escape, and a URL carrying a literal
// quote is malformed anyway -- dropping it is better than emitting a header
// that silently truncates the action.
func viewAction(label, url string) string {
	return fmt.Sprintf("view, %s, %q, clear=true", label, strings.ReplaceAll(url, `"`, ""))
}

// message is what a person reads. Separate from the sending so it can be
// tested without a server.
//
// The title is what identifies the thing, because ntfy groups by it and two
// services of the same name on different hosts must not collapse together.
// The body is the change.
func message(host string, e queue.Entry, k kind, reason string) (title, body string) {
	title = e.Service
	if host != "" {
		title = fmt.Sprintf("%s on %s", e.Service, host)
	}

	body = change(e)
	switch k {
	case failedApply:
		body += " — auto-apply failed"
		// The updater's own words. Why an apply failed is its business, and a
		// sentence composed here would be one this notifier had to keep in
		// agreement with an updater it knows nothing about.
		if reason != "" {
			body += "\n" + reason
		}
	case rolledBack:
		body += " — rolled back and blocked"
		if reason != "" {
			body += "\n" + reason
		}
	case held:
		body += " — held until this is fixed"
		if reason != "" {
			body += "\n" + reason
		}
	default:
		body += " — waiting for approval"
	}
	return title, body
}

// change is the update itself, without what is being done about it.
func change(e queue.Entry) string {
	// A digest move has no version pair -- Kind is empty for exactly that
	// reason -- so there is no "x to y" to write. What moved is the tag.
	if e.Kind == "" {
		if e.Digest != "" {
			return fmt.Sprintf("%s moved (%s)", e.Tag, shortDigest(e.Digest))
		}
		return fmt.Sprintf("%s moved", e.Tag)
	}
	return fmt.Sprintf("%s → %s (%s)", e.From, e.To, e.Kind)
}

// shortDigest is the first 12 hex characters, the length docker itself shows.
// A full digest is 71 characters and says nothing more to a person.
func shortDigest(d string) string {
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return "sha256:" + d
}
