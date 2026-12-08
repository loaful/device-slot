package cli

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lock"
	"github.com/loaful/device-slot/internal/provider"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/sanitize"
	"github.com/loaful/device-slot/internal/tunnel"
)

// --- provider serve settings ---

// serveSettings are the effective `provider serve` inputs. Each comes from
// its flag (in.Given), then its environment variable where one exists, then
// <stateDir>/provider/config.json, then the built-in default.
type serveSettings struct {
	BrokerURL    string
	Mux          tunnel.MuxMode
	Direct       bool
	ApprovalTTL  time.Duration
	Notify       string
	HostID       string
	HostIDSource string
}

func resolveServeSettings(env *registry.Env, in registry.Input, stateDir string) (serveSettings, error) {
	cfg, _, err := provider.LoadProviderConfig(stateDir)
	if err != nil {
		return serveSettings{}, err
	}
	var s serveSettings

	s.BrokerURL = resolveBrokerURL(env, in.Str("broker"))
	if s.BrokerURL == "" {
		s.BrokerURL = cfg.Broker
	}
	if s.BrokerURL == "" {
		return serveSettings{}, registry.UsageFor(env.Program, []string{"provider", "serve"},
			"--broker (or DEVICE_SLOT_BROKER, or `%s provider setup --broker <url>`) is required", env.Program)
	}

	switch {
	case in.Given("mux"):
		s.Mux = tunnel.MuxMode(in.Str("mux"))
	case cfg.Mux != "":
		s.Mux = tunnel.MuxMode(cfg.Mux)
	default:
		s.Mux = tunnel.DefaultMuxMode
	}

	switch {
	case in.Given("direct") && in.Given("no-direct"):
		return serveSettings{}, registry.UsageFor(env.Program, []string{"provider", "serve"}, "--direct and --no-direct conflict")
	case in.Given("direct"):
		s.Direct = true
	case in.Given("no-direct"):
		s.Direct = false
	default:
		s.Direct = cfg.Direct != nil && *cfg.Direct
	}

	switch {
	case in.Given("approval-ttl"):
		s.ApprovalTTL = in.Duration("approval-ttl")
	case cfg.ApprovalTTL != "":
		s.ApprovalTTL = cfg.ApprovalTTLDuration()
	default:
		s.ApprovalTTL = provider.DefaultApprovalTTL
	}

	switch {
	case in.Given("notify"):
		s.Notify = in.Str("notify")
		if s.Notify != provider.NotifyAuto && s.Notify != provider.NotifyOff {
			return serveSettings{}, registry.UsageFor(env.Program, []string{"provider", "serve"}, "--notify must be %s or %s", provider.NotifyAuto, provider.NotifyOff)
		}
	case cfg.Notify != "":
		s.Notify = cfg.Notify
	default:
		// Off unless asked for: the caller's clickable link is the owner's
		// path to the dialog, and the log line still records each arrival.
		s.Notify = provider.NotifyOff
	}

	// The host id: an explicit --host (refused later if it differs from an
	// initialized host_key.json), else the persisted id, else a new host-<hex>
	// minted on the first real serve. Reading never mints one.
	persisted, _, err := readOfflineHostIdentity(stateDir)
	if err != nil {
		return serveSettings{}, err
	}
	switch {
	case in.Given("host"):
		s.HostID, s.HostIDSource = in.Str("host"), "flag"
	case persisted != "":
		s.HostID, s.HostIDSource = persisted, "host_key.json"
	default:
		s.HostID, s.HostIDSource = "", "generated on first serve"
	}
	return s, nil
}

// --- provider setup ---

type providerSetupResult struct {
	ConfigPath string                  `json:"config_path"`
	Exists     bool                    `json:"exists"`
	Config     provider.ProviderConfig `json:"config"`
	Changed    bool                    `json:"changed"`
	DryRun     bool                    `json:"dry_run"`
	Write      bool                    `json:"write"`
	NextAction string                  `json:"next_action,omitempty"`
}

var setupFlagKeys = map[string]string{
	"broker": "broker", "mux": "mux", "direct": "direct", "no-direct": "direct",
	"approval-ttl": "approval_ttl", "notify": "notify", "executor": "executor", "slot": "slot", "unset": "",
}

func runProviderSetup(env *registry.Env, in registry.Input) (registry.Result, error) {
	path := []string{"provider", "setup"}
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	cur, found, err := provider.LoadProviderConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	res := providerSetupResult{ConfigPath: provider.ProviderConfigPath(stateDir), Exists: found, Config: cur}

	write := false
	for flag := range setupFlagKeys {
		if in.Given(flag) {
			write = true
		}
	}
	if !write {
		if !found {
			res.NextAction = env.Program + " provider setup --broker <url>"
		}
		return ok(res)
	}
	if in.Given("direct") && in.Given("no-direct") {
		return registry.Result{}, registry.UsageFor(env.Program, path, "--direct and --no-direct conflict")
	}
	// Validate against the current snapshot first, so a refused setup
	// creates nothing (not even pool.lock).
	next, err := applySetupFlags(env, in, cur)
	if err != nil {
		return registry.Result{}, err
	}
	if in.Bool("dry-run") {
		res.Write, res.DryRun, res.Config = true, true, next
		res.Changed = !found || !reflect.DeepEqual(cur, next)
		return ok(res)
	}
	// The read-modify-write runs under the state root's pool.lock with the
	// re-read inside it, so concurrent setups each keep the other's keys.
	h, err := lock.Acquire(context.Background(), stateDir, lock.DefaultTimeout)
	if err != nil {
		return registry.Result{}, err
	}
	defer func() { _ = h.Release() }()
	cur, found, err = provider.LoadProviderConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	if next, err = applySetupFlags(env, in, cur); err != nil {
		return registry.Result{}, err
	}
	res.Write, res.Config = true, next
	res.Changed = !found || !reflect.DeepEqual(cur, next)
	if res.Changed {
		if err := provider.SaveProviderConfig(stateDir, next); err != nil {
			return registry.Result{}, err
		}
	}
	res.Exists = true
	return ok(res)
}

// applySetupFlags returns cur with the given setup flags applied.
func applySetupFlags(env *registry.Env, in registry.Input, cur provider.ProviderConfig) (provider.ProviderConfig, error) {
	path := []string{"provider", "setup"}
	next := cur
	next.Version = provider.ProviderConfigVersion
	if in.Given("unset") {
		for _, key := range strings.Split(in.Str("unset"), ",") {
			for flag, k := range setupFlagKeys {
				if k == key && in.Given(flag) {
					return provider.ProviderConfig{}, registry.UsageFor(env.Program, path, "--unset %s conflicts with --%s", key, flag)
				}
			}
			switch key {
			case "broker":
				next.Broker = ""
			case "mux":
				next.Mux = ""
			case "direct":
				next.Direct = nil
			case "approval_ttl":
				next.ApprovalTTL = ""
			case "notify":
				next.Notify = ""
			case "executor":
				next.Executor = ""
			case "slot":
				next.Slot = ""
			default:
				return provider.ProviderConfig{}, registry.UsageFor(env.Program, path, "--unset takes keys from %s", strings.Join(provider.ProviderConfigKeys, ","))
			}
		}
	}
	if in.Given("broker") {
		next.Broker = in.Str("broker")
	}
	if in.Given("mux") {
		next.Mux = in.Str("mux")
	}
	if in.Given("direct") || in.Given("no-direct") {
		v := in.Given("direct")
		next.Direct = &v
	}
	if in.Given("approval-ttl") {
		next.ApprovalTTL = in.Duration("approval-ttl").String()
	}
	if in.Given("notify") {
		next.Notify = in.Str("notify")
	}
	if in.Given("executor") {
		next.Executor = in.Str("executor")
	}
	if in.Given("slot") {
		next.Slot = in.Str("slot")
	}
	if err := next.Validate(); err != nil {
		return provider.ProviderConfig{}, err
	}
	return next, nil
}

func textProviderSetup(d any) string {
	r := d.(providerSetupResult)
	var b strings.Builder
	switch {
	case r.DryRun:
		fmt.Fprintf(&b, "dry-run provider setup (changed=%v): %s\n", r.Changed, r.ConfigPath)
	case r.Write:
		fmt.Fprintf(&b, "provider setup (changed=%v): %s\n", r.Changed, r.ConfigPath)
	case !r.Exists:
		fmt.Fprintf(&b, "provider config: none yet at %s\n", r.ConfigPath)
	default:
		fmt.Fprintf(&b, "provider config: %s\n", r.ConfigPath)
	}
	c := r.Config
	direct := "unset"
	if c.Direct != nil {
		direct = fmt.Sprint(*c.Direct)
	}
	for _, kv := range [][2]string{{"broker", c.Broker}, {"mux", c.Mux}, {"direct", direct}, {"approval_ttl", c.ApprovalTTL}, {"notify", c.Notify}, {"executor", c.Executor}, {"slot", c.Slot}} {
		v := kv[1]
		if v == "" {
			v = "unset"
		}
		fmt.Fprintf(&b, "  %-12s %s\n", kv[0], v)
	}
	if r.NextAction != "" {
		fmt.Fprintf(&b, "next: %s\n", r.NextAction)
	}
	return strings.TrimRight(b.String(), "\n")
}

// --- provider share ---

type shareExecutor struct {
	Name      string `json:"name"`
	Trust     string `json:"trust"`
	Audience  string `json:"audience"`
	MaxTTLSec int    `json:"max_ttl_sec"`
}

// shareCard is what a host owner hands a Caller. It is an allowlist: no
// secret, home path, state path, pending request, or principal list.
type shareCard struct {
	Ready          bool              `json:"ready"`
	Source         string            `json:"source"` // live (host.sock answered) or offline
	Availability   string            `json:"availability"`
	NotReady       []string          `json:"not_ready,omitempty"`
	NextAction     string            `json:"next_action,omitempty"`
	Broker         string            `json:"broker,omitempty"`
	HostID         string            `json:"host_id,omitempty"`
	HostPub        string            `json:"host_pub,omitempty"`
	HostPubFP      string            `json:"host_pub_fp,omitempty"`
	Executor       *shareExecutor    `json:"executor,omitempty"`
	Slot           string            `json:"slot,omitempty"`
	ApprovalTTLSec int               `json:"approval_ttl_sec"`
	CallerEnv      map[string]string `json:"caller_env,omitempty"`
	CallerExec     string            `json:"caller_exec,omitempty"`
}

// shareView is the host state a card is projected from, live or offline.
type shareView struct {
	live           bool
	broker         string
	hostID         string
	hostPub        string
	connected      bool
	draining       bool
	approvalTTLSec int
	executors      []provider.ExecutorProfile
	slots          map[string]string // serial -> live state (live view only)
	slotErrs       map[string]string // serial -> why its state is unknown
}

func runProviderShare(env *registry.Env, in registry.Input) (registry.Result, error) {
	stateDir, err := StateDir(env.Legacy, env.Getenv, env.Home)
	if err != nil {
		return registry.Result{}, err
	}
	cfg, _, err := provider.LoadProviderConfig(stateDir)
	if err != nil {
		return registry.Result{}, err
	}
	view, err := readShareView(stateDir, cfg)
	if err != nil {
		return registry.Result{}, err
	}
	card, err := buildShareCard(env.Program, view, cfg, in.Str("executor"), in.Str("slot"))
	if err != nil {
		return registry.Result{}, err
	}
	return ok(card)
}

func readShareView(stateDir string, cfg provider.ProviderConfig) (shareView, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if resp, cerr := provider.CallHostControl(ctx, provider.HostControlSocket(stateDir), provider.HostControlReq{Op: "status"}); cerr == nil && resp != nil {
		var st provider.HostStatus
		if jerr := json.Unmarshal(resp.Data, &st); jerr == nil {
			v := shareView{
				live:           true,
				broker:         st.BrokerURL,
				hostID:         st.HostID,
				hostPub:        st.HostPub,
				connected:      st.ConnectedToBroker,
				draining:       st.Draining,
				approvalTTLSec: st.ApprovalTTLSec,
				executors:      st.Executors,
				slots:          map[string]string{},
				slotErrs:       map[string]string{},
			}
			for _, s := range st.Slots {
				v.slots[s.Serial] = s.State
				if s.StateError != "" {
					v.slotErrs[s.Serial] = s.StateError
				}
			}
			return v, nil
		}
	}
	v := shareView{broker: cfg.Broker, approvalTTLSec: int(provider.DefaultApprovalTTL / time.Second)}
	if d := cfg.ApprovalTTLDuration(); d > 0 {
		v.approvalTTLSec = int(d / time.Second)
	}
	hostID, hostPub, err := readOfflineHostIdentity(stateDir)
	if err != nil {
		return shareView{}, err
	}
	v.hostID, v.hostPub = hostID, hostPub
	execs, err := readOfflineExecutorProfiles(stateDir)
	if err != nil {
		return shareView{}, err
	}
	v.executors = execs
	return v, nil
}

// readOfflineHostIdentity reads host_key.json's id and public key without
// creating anything; a missing file is ("", "", nil).
func readOfflineHostIdentity(stateDir string) (hostID, hostPub string, err error) {
	raw, err := os.ReadFile(filepath.Join(provider.ProviderDir(stateDir), "host_key.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", envelope.New(envelope.CodeInternal, "read provider host_key.json: %v", err)
	}
	var hi provider.HostIdentity
	if err := json.Unmarshal(raw, &hi); err != nil {
		return "", "", envelope.New(envelope.CodeInvalidInput, "corrupt provider host_key.json: %v", err)
	}
	return hi.HostID, hi.PubKey, nil
}

// readOfflineExecutorProfiles reads executors.json without creating anything.
func readOfflineExecutorProfiles(stateDir string) ([]provider.ExecutorProfile, error) {
	raw, err := os.ReadFile(filepath.Join(provider.ProviderDir(stateDir), "executors.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, envelope.New(envelope.CodeInternal, "read provider executors.json: %v", err)
	}
	var list []provider.ExecutorProfile
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, envelope.New(envelope.CodeInvalidInput, "corrupt provider executors.json: %v", err)
	}
	return list, nil
}

func buildShareCard(program string, v shareView, cfg provider.ProviderConfig, wantExec, wantSlot string) (shareCard, error) {
	card := shareCard{Source: "offline", Availability: "unknown", ApprovalTTLSec: v.approvalTTLSec}
	if v.live {
		card.Source = "live"
	}
	notReady := func(why string) { card.NotReady = append(card.NotReady, why) }

	if v.broker == "" {
		notReady(fmt.Sprintf("no broker: run `%s provider setup --broker <url>`", program))
	} else {
		if err := provider.CheckShareBrokerURL(v.broker); err != nil {
			return shareCard{}, err
		}
		card.Broker = v.broker
	}

	card.HostID = v.hostID
	if v.hostID == "" || v.hostPub == "" {
		notReady(fmt.Sprintf("no host identity yet: run `%s provider serve` once", program))
	} else {
		raw, err := base64.StdEncoding.DecodeString(v.hostPub)
		if err != nil || len(raw) != ed25519.PublicKeySize {
			return shareCard{}, envelope.New(envelope.CodeInvalidInput, "host public key in host_key.json is not a base64 Ed25519 key")
		}
		card.HostPub = v.hostPub
		card.HostPubFP = tunnel.KeyFingerprint(raw)
	}

	execName := firstNonEmpty(wantExec, cfg.Executor)
	if execName == "" && len(v.executors) == 1 {
		execName = v.executors[0].Name
	}
	var prof *provider.ExecutorProfile
	for i := range v.executors {
		if v.executors[i].Name == execName {
			prof = &v.executors[i]
		}
	}
	switch {
	case execName == "" && len(v.executors) == 0:
		notReady(fmt.Sprintf("no executor enrolled: run `%s provider enroll <executor> ...`", program))
	case execName == "":
		notReady("several executors enrolled: pass --executor (" + strings.Join(executorNames(v.executors), ", ") + ")")
	case prof == nil:
		notReady(fmt.Sprintf("executor %q is not enrolled on this host", execName))
	default:
		// The card's exec line is a diskless device-code request, so its
		// audience and TTL cap are the device-code ones the host enforces.
		card.Executor = &shareExecutor{
			Name:      prof.Name,
			Trust:     string(prof.Trust),
			Audience:  prof.Audience(""),
			MaxTTLSec: provider.DeviceCodeMaxTTLSec(*prof),
		}
	}

	slotID := firstNonEmpty(wantSlot, cfg.Slot)
	if slotID == "" && prof != nil {
		switch permitted := permittedSlots(*prof, v); len(permitted) {
		case 1:
			slotID = permitted[0]
		case 0:
			notReady("no permitted slot is known: pass --slot <serial>")
		default:
			notReady("several slots permitted: pass --slot (" + strings.Join(permitted, ", ") + ")")
		}
	}
	card.Slot = slotID
	if slotID != "" && prof != nil && !prof.AllowsSlot(slotID) {
		notReady(fmt.Sprintf("slot %q is not permitted for executor %q", slotID, prof.Name))
	}

	if !v.live {
		card.NextAction = program + " provider serve"
		notReady("provider is not running (host.sock did not answer)")
	} else {
		if !v.connected {
			notReady("provider is not connected to the broker")
		}
		if v.draining {
			notReady("provider is draining")
		}
		if slotID != "" {
			if st, found := v.slots[slotID]; found {
				card.Availability = st
				switch {
				case v.slotErrs[slotID] != "":
					// The diagnostic names state paths; the card stays an
					// allowlist and points to the local status instead.
					notReady(fmt.Sprintf("slot %q state could not be read: see `%s provider status`", slotID, program))
				case st != "free":
					notReady(fmt.Sprintf("slot %q is %s", slotID, st))
				}
			} else {
				card.Availability = "absent"
				notReady(fmt.Sprintf("slot %q is not attached to this host", slotID))
			}
		}
	}
	card.Ready = len(card.NotReady) == 0

	if card.Broker != "" && card.HostPub != "" && card.Executor != nil && slotID != "" {
		ttl := time.Duration(card.Executor.MaxTTLSec) * time.Second
		if ttl > 10*time.Minute {
			ttl = 10 * time.Minute
		}
		card.CallerEnv = map[string]string{"DEVICE_SLOT_BROKER": card.Broker, "DEVICE_SLOT_HOST_PUB": card.HostPub}
		// Every value is one shell word; <command> stays a placeholder.
		card.CallerExec = sanitize.Command("device-slot", "--json", "exec", "--device-code", "--transport", "relay",
			"--broker", card.Broker, "--host", card.HostID, "--host-pub", card.HostPub,
			"--executor", card.Executor.Name, "--slot", slotID, "--ttl", shortDuration(ttl), "--wait", "3m") + " -- <command>"
	}
	return card, nil
}

func permittedSlots(prof provider.ExecutorProfile, v shareView) []string {
	var out []string
	if v.live {
		for serial := range v.slots {
			if prof.AllowsSlot(serial) {
				out = append(out, serial)
			}
		}
	} else {
		out = append(out, prof.Slots...)
	}
	sort.Strings(out)
	return out
}

func executorNames(list []provider.ExecutorProfile) []string {
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, e.Name)
	}
	sort.Strings(out)
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// shortDuration renders 10m0s as 10m and 1h30m0s as 1h30m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func textProviderShare(d any) string {
	c := d.(shareCard)
	var b strings.Builder
	state := "READY"
	if !c.Ready {
		state = "NOT READY"
	}
	fmt.Fprintf(&b, "device-slot share card: %s (%s, slot %s)\n", state, c.Source, c.Availability)
	for _, why := range c.NotReady {
		fmt.Fprintf(&b, "  not ready: %s\n", why)
	}
	line := func(label, val string) {
		if val != "" {
			fmt.Fprintf(&b, "  %-14s %s\n", label+":", val)
		}
	}
	line("broker", c.Broker)
	line("host", c.HostID)
	if c.HostPub != "" {
		line("host pub", c.HostPub+" (fp "+c.HostPubFP+")")
	}
	if c.Executor != nil {
		line("executor", fmt.Sprintf("%s (trust %s, max ttl %ds)", c.Executor.Name, c.Executor.Trust, c.Executor.MaxTTLSec))
		line("audience", c.Executor.Audience)
	}
	line("slot", c.Slot)
	line("approval TTL", fmt.Sprintf("%ds", c.ApprovalTTLSec))
	if c.CallerExec != "" {
		b.WriteString("Caller:\n")
		keys := make([]string, 0, len(c.CallerEnv))
		for k := range c.CallerEnv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "  export %s=%s\n", k, sanitize.ShellWord(c.CallerEnv[k]))
		}
		fmt.Fprintf(&b, "  %s\n", c.CallerExec)
	}
	if c.NextAction != "" {
		fmt.Fprintf(&b, "next: %s\n", c.NextAction)
	}
	return strings.TrimRight(b.String(), "\n")
}
