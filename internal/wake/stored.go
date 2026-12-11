package wake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"syscall"
	"time"

	"github.com/jaspreetmalak/UnitedBots/internal/secretbox"
	"github.com/jaspreetmalak/UnitedBots/internal/store"
)

// Adapter names, as stored in wake_targets.adapter.
const (
	AdapterClaude  = "claude"
	AdapterGrok    = "grok"
	AdapterChatGPT = "chatgpt"
)

// Trigger is a vendor wake trigger as a person enters it in the dashboard.
// Every field except Adapter is a secret: a trigger URL can itself be a
// capability. A Trigger is only ever stored sealed.
type Trigger struct {
	Adapter string `json:"-"`
	URL     string `json:"url"`
	// Secret is the bearer token (Claude, ChatGPT) or the signing secret (Grok).
	Secret string `json:"secret"`
	// ConversationKey is optional and ChatGPT only.
	ConversationKey string `json:"conversation_key,omitempty"`
}

var (
	claudeFirePath     = regexp.MustCompile(`^/v1/claude_code/routines/trig_[A-Za-z0-9]+/fire$`)
	chatGPTTriggerPath = regexp.MustCompile(`^/v1/workspace_agents/[A-Za-z0-9_-]+/trigger$`)
)

// TriggerURLProblems says what is wrong with a trigger URL for an adapter, or
// returns nothing when it is acceptable.
//
// Pinning the host and path where the vendor documents them means a wrongly
// pasted URL is refused instead of carrying a bearer token to the wrong
// place. Grok does not document the shape of its webhook URLs, so only the
// scheme can be checked there. The messages never echo the URL. insecure
// allows plain http and skips the vendor checks; it is for local rehearsal.
func TriggerURLProblems(adapter, raw string, insecure bool) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return []string{"is not a valid URL"}
	}
	var problems []string
	if u.User != nil {
		problems = append(problems, "must not contain credentials")
	}
	if insecure {
		return problems
	}
	if u.Scheme != "https" {
		problems = append(problems, "must use https")
	}
	var host string
	var path *regexp.Regexp
	switch adapter {
	case AdapterClaude:
		host, path = "api.anthropic.com", claudeFirePath
	case AdapterChatGPT:
		host, path = "api.chatgpt.com", chatGPTTriggerPath
	}
	if host != "" && u.Host != host {
		problems = append(problems, "must point at "+host)
	}
	if path != nil && !path.MatchString(u.Path) {
		problems = append(problems, "does not look like the vendor's trigger URL; copy it again from the vendor's UI")
	}
	return problems
}

// Limits on what a person may save, so a stored trigger stays small.
const (
	maxTriggerURL    = 2000
	maxTriggerSecret = 4000
	maxConversation  = 200
)

// Validate checks a trigger before it is saved. The returned messages are
// safe to show: they name the field, never its value.
func (t Trigger) Validate(insecure bool) []string {
	var problems []string
	switch t.Adapter {
	case AdapterClaude, AdapterGrok, AdapterChatGPT:
	default:
		return []string{"Choose which assistant this trigger belongs to."}
	}
	switch {
	case t.URL == "":
		problems = append(problems, "The trigger URL is required.")
	case len(t.URL) > maxTriggerURL:
		problems = append(problems, "The trigger URL is too long.")
	default:
		for _, p := range TriggerURLProblems(t.Adapter, t.URL, insecure) {
			problems = append(problems, "The trigger URL "+p+".")
		}
	}
	switch {
	case t.Secret == "":
		problems = append(problems, "The token or signing secret is required.")
	case len(t.Secret) > maxTriggerSecret:
		problems = append(problems, "The token or signing secret is too long.")
	case t.Adapter == AdapterGrok:
		if _, err := decodeWebhookSecret(t.Secret); err != nil {
			problems = append(problems, "The Grok signing secret must start with whsec_ and be copied whole.")
		}
	}
	if len(t.ConversationKey) > maxConversation {
		problems = append(problems, "The conversation key is too long.")
	}
	return problems
}

// sender builds the adapter for a trigger.
func (t Trigger) sender(client *http.Client, clock func() time.Time) (Sender, error) {
	switch t.Adapter {
	case AdapterClaude:
		return NewClaude(t.URL, t.Secret, "", client), nil
	case AdapterGrok:
		return NewGrok(t.URL, t.Secret, client, clock)
	case AdapterChatGPT:
		return NewChatGPT(t.URL, t.Secret, t.ConversationKey, client), nil
	}
	return nil, errors.New("unknown adapter")
}

// sealContext binds a sealed trigger to its row. The adapter is part of it,
// so changing the adapter column of a stored row does not send one vendor's
// token to another vendor.
func sealContext(who store.AgentRef, adapter string) string {
	return "wake_target|" + who.Workspace + "|" + who.ID + "|" + adapter
}

// SealTrigger encrypts a trigger for storage in the given agent's row.
func SealTrigger(box *secretbox.Box, who store.AgentRef, t Trigger) ([]byte, error) {
	plain, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	return box.Seal(plain, sealContext(who, t.Adapter))
}

// openTrigger decrypts a stored trigger.
func openTrigger(box *secretbox.Box, row store.WakeTarget) (Trigger, error) {
	plain, err := box.Open(row.Sealed, sealContext(row.Agent, row.Adapter))
	if err != nil {
		return Trigger{}, err
	}
	t := Trigger{Adapter: row.Adapter}
	if err := json.Unmarshal(plain, &t); err != nil {
		return Trigger{}, errors.New("stored trigger is not readable")
	}
	return t, nil
}

// StoredSource turns the triggers people saved in the dashboard into wake
// targets for the dispatcher. It reads them afresh each time, so a trigger
// saved, replaced or removed in the dashboard takes effect on the next tick
// without a restart.
type StoredSource struct {
	store    *store.Store
	box      *secretbox.Box
	client   *http.Client
	insecure bool
	clock    func() time.Time
	log      *slog.Logger

	mu     sync.Mutex
	warned map[store.AgentRef]time.Time // by the row version that was warned about
}

// NewStoredSource returns a source that decrypts with box and sends through
// client. Use NewGuardedHTTPClient in production: the URLs come from
// customers.
func NewStoredSource(st *store.Store, box *secretbox.Box, client *http.Client, insecure bool, clock func() time.Time, log *slog.Logger) *StoredSource {
	return &StoredSource{store: st, box: box, client: client, insecure: insecure, clock: clock, log: log,
		warned: make(map[store.AgentRef]time.Time)}
}

// Targets implements Source.
func (s *StoredSource) Targets(ctx context.Context) ([]Target, error) {
	rows, err := s.store.AllWakeTargets(ctx)
	if err != nil {
		return nil, err
	}
	targets := make([]Target, 0, len(rows))
	for _, row := range rows {
		sender, err := s.senderFor(row)
		if err != nil {
			s.warnOnce(row, err)
			continue
		}
		targets = append(targets, Target{Workspace: row.Agent.Workspace, AgentID: row.Agent.ID, Sender: sender})
	}
	return targets, nil
}

func (s *StoredSource) senderFor(row store.WakeTarget) (Sender, error) {
	t, err := openTrigger(s.box, row)
	if err != nil {
		return nil, err
	}
	// Checked again at use, not only when saved: the rules may have been
	// tightened since, and the row may have been written by other means.
	if problems := TriggerURLProblems(t.Adapter, t.URL, s.insecure); len(problems) > 0 {
		return nil, errors.New("trigger URL " + problems[0])
	}
	return t.sender(s.client, s.clock)
}

// warnOnce logs a stored trigger that cannot be used, once per saved version,
// so a broken row does not fill the log on every tick. The error never
// contains the trigger.
func (s *StoredSource) warnOnce(row store.WakeTarget, err error) {
	s.mu.Lock()
	seen := s.warned[row.Agent].Equal(row.UpdatedAt)
	s.warned[row.Agent] = row.UpdatedAt
	s.mu.Unlock()
	if !seen {
		s.log.Warn("saved wake trigger cannot be used; save it again in the dashboard",
			"agent", row.Agent.String(), "adapter", row.Adapter, "err", err)
	}
}

// NewGuardedHTTPClient returns a client for trigger URLs that customers
// supply. On top of NewHTTPClient's rules (no redirects) it refuses to
// connect to anything but a public address on port 443, and it ignores proxy
// settings so that the check always sees the real destination.
//
// The check runs when the connection is made, on the address actually being
// dialed, so a hostname that resolves to an internal address is refused no
// matter what it resolved to when the trigger was saved.
func NewGuardedHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Timeout: 10 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if port != "443" || ip == nil || !isPublicIP(ip) {
				return errBlockedAddress
			}
			return nil
		},
	}
	client := NewHTTPClient(timeout)
	client.Transport = &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return client
}

var errBlockedAddress = errors.New("wake: destination is not a public https address")

// notPublic lists address ranges that are routable in some networks but are
// not the public internet, beyond what net.IP's own predicates cover.
var notPublic = mustCIDRs(
	"0.0.0.0/8",       // "this network"
	"100.64.0.0/10",   // carrier-grade NAT, also used for platform-internal networks
	"192.0.0.0/24",    // protocol assignments
	"192.0.2.0/24",    // documentation
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // documentation
	"203.0.113.0/24",  // documentation
	"240.0.0.0/4",     // reserved, includes broadcast
	"64:ff9b::/96",    // NAT64, maps onto IPv4 space
	"2001:db8::/32",   // documentation
)

func mustCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(fmt.Sprintf("bad CIDR %q: %v", c, err))
		}
		nets = append(nets, n)
	}
	return nets
}

// isPublicIP reports whether ip is an address on the public internet.
func isPublicIP(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4 // also unwraps IPv4-mapped IPv6 addresses
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() {
		return false
	}
	for _, n := range notPublic {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}
