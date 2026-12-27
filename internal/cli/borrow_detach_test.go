package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adb"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/lend"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/store"
)

// borrowDetachRig: a loopback broker, an in-process Provider that answers
// `lend accept` with a scripted consent, and the real binary as the Caller
// in its own state root.
type borrowDetachRig struct {
	t          *testing.T
	broker     string
	deviceSlot string
	callState  string
	callHome   string
	provState  string
	provHome   string
	adbPort    string
}

func newBorrowDetachRig(t *testing.T) *borrowDetachRig {
	t.Helper()
	_, brokerURL := startBorrowE2EBroker(t)
	adbPort := startBorrowE2EUpstreamADB(t, "USB-DET-1", "OTHER-PHONE", map[string]string{"ro.product.model": "Pixel_9"})
	r := &borrowDetachRig{
		t:          t,
		broker:     brokerURL,
		deviceSlot: testBinaries(t),
		callState:  shortCLIStateDir(t, "ds-bdc-"),
		callHome:   shortCLIStateDir(t, "ds-bdh-"),
		provState:  shortCLIStateDir(t, "ds-bdp-"),
		provHome:   shortCLIStateDir(t, "ds-bdq-"),
		adbPort:    adbPort,
	}
	if _, err := lend.SaveConfig(r.provState, lend.Config{Version: lend.ConfigVersion, Brokers: []string{brokerURL}, Transport: lend.TransportRelay}); err != nil {
		t.Fatal(err)
	}
	// Caller workers hold no lease file: stop them by command line, before
	// the broker and the fake upstream wait for their connections.
	t.Cleanup(func() {
		for _, pid := range liveDetachedWorkers(t, r.deviceSlot) {
			if n, err := strconv.Atoi(pid); err == nil {
				_ = syscall.Kill(n, syscall.SIGKILL)
			}
		}
	})
	return r
}

func (r *borrowDetachRig) caller(args ...string) offerCall {
	r.t.Helper()
	cmd := exec.Command(r.deviceSlot, args...)
	cmd.Env = []string{"HOME=" + r.callHome, "PATH=/usr/bin:/bin", "DEVICE_SLOT_STATE_DIR=" + r.callState}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	start := time.Now()
	err := cmd.Run()
	c := offerCall{stdout: out.String(), stderr: errb.String(), took: time.Since(start)}
	if ee, ok := err.(*exec.ExitError); ok {
		c.code = ee.ExitCode()
	} else if err != nil {
		r.t.Fatalf("run %v: %v", args, err)
	}
	return c
}

func (r *borrowDetachRig) detach(extra ...string) map[string]any {
	r.t.Helper()
	c := r.caller(append([]string{"--json", "borrow", "--broker", r.broker, "--detach", "--ttl", "2m", "--transport", "relay"}, extra...)...)
	if c.took > 2*time.Second {
		r.t.Fatalf("borrow --detach took %s", c.took)
	}
	return offerData(r.t, c)
}

// provide runs the owner's `lend accept` on webURL with action in the
// background and returns its exit code channel.
func (r *borrowDetachRig) provide(webURL string, action lend.ConsentAction) <-chan int {
	done := make(chan int, 1)
	go func() {
		env := map[string]string{"DEVICE_SLOT_STATE_DIR": r.provState, "DEVICE_SLOT_ADB_PORT": r.adbPort, "HOME": r.provHome}
		done <- Execute(BuildFor(registry.DefaultProgram), Process{
			Argv0:   "device-slot",
			Args:    []string{"--json", "lend", "accept"},
			Getenv:  func(k string) string { return env[k] },
			Environ: func() []string { return nil },
			Home:    r.provHome,
			Cwd:     r.provHome,
			ADB: borrowTestADBClient{devices: map[string]adb.DeviceInfo{
				"USB-DET-1": {Serial: "USB-DET-1", State: "device", Props: map[string]string{"model": "Pixel_9", "transport_id": "17"}},
			}},
			LendPresenter: lend.PresenterFunc(func(context.Context, lend.ConsentPrompt) (lend.ConsentSelection, error) {
				return lend.ConsentSelection{Action: action, Serial: "USB-DET-1", Rights: lend.RightsDebug, TTL: 90 * time.Second}, nil
			}),
			Streams: envelope.Streams{In: strings.NewReader(webURL + "\n"), Out: &bytes.Buffer{}, Err: &bytes.Buffer{}},
		})
	}()
	return done
}

func (r *borrowDetachRig) errOf(c offerCall) *envelope.Error {
	r.t.Helper()
	var env struct {
		Error *envelope.Error `json:"error"`
	}
	if err := json.Unmarshal([]byte(c.stdout), &env); err != nil || env.Error == nil {
		r.t.Fatalf("want an error envelope, got exit %d: %s %s", c.code, c.stdout, c.stderr)
	}
	return env.Error
}

func (r *borrowDetachRig) status(id string) map[string]any {
	r.t.Helper()
	return offerData(r.t, r.caller("--json", "borrow", "status", "--request", id))
}

// linkSecrets extracts the rid and the seed from a web_url fragment.
func linkSecrets(t *testing.T, webURL string) (rid, seed string) {
	t.Helper()
	u, err := url.Parse(webURL)
	if err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(u.Fragment)
	if err != nil || q.Get("r") == "" || q.Get("i") == "" {
		t.Fatalf("web_url fragment lacks r/i: %v", err)
	}
	return q.Get("r"), q.Get("i")
}

// TestBorrowDetachLifecycle witnesses spec §9.8 and §4.8 on the real binary:
// `borrow --detach` exits 0 within 2 s with web_url and request_id and no
// rid; wait returns retryable lease_pending before the owner answers and the
// hold envelope after the Grant (twice); status tracks the phases; release
// works while live and ends the session; and nothing secret reaches the
// Caller's state root.
func TestBorrowDetachLifecycle(t *testing.T) {
	r := newBorrowDetachRig(t)
	d := r.detach()
	id, _ := d["request_id"].(string)
	webURL, _ := d["web_url"].(string)
	if !store.ValidBorrowRequestID(id) || !strings.Contains(webURL, "/open#") {
		t.Fatalf("detach output = %v", d)
	}
	for _, k := range []string{"rid", "direct_url", "broker"} {
		if _, ok := d[k]; ok {
			t.Fatalf("detach output carries %q", k)
		}
	}
	rid, seed := linkSecrets(t, webURL)
	if d["wait_argv"] == nil || d["release_argv"] == nil || d["caller_fingerprint"] == "" || d["offer_expires_at"] == "" {
		t.Fatalf("detach output = %v", d)
	}

	if st := r.status(id); st["phase"] != "pending" {
		t.Fatalf("status before consent = %v", st)
	}
	c := r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "500ms")
	if e := r.errOf(c); c.code != 5 || e.Code != envelope.CodeLeasePending || !e.Retryable {
		t.Fatalf("wait before consent = %d %+v", c.code, e)
	}
	// A wait client killed mid-wait leaves the request untouched.
	killed := exec.Command(r.deviceSlot, "--json", "borrow", "wait", "--request", id, "--timeout", "30s")
	killed.Env = []string{"HOME=" + r.callHome, "PATH=/usr/bin:/bin", "DEVICE_SLOT_STATE_DIR=" + r.callState}
	if err := killed.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	_ = killed.Process.Kill()
	_ = killed.Wait()
	if st := r.status(id); st["phase"] != "pending" {
		t.Fatalf("status after a killed wait = %v", st)
	}

	provDone := r.provide(webURL, lend.ActionGrant)
	hold := offerData(t, r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "30s"))
	lease, _ := hold["lease_id"].(string)
	if lease == "" || hold["android_serial"] != "USB-DET-1" || !strings.HasPrefix(hold["adb_server_socket"].(string), "localfilesystem:") || hold["control_socket"] == nil {
		t.Fatalf("wait hold = %v", hold)
	}
	if again := offerData(t, r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "1s")); again["lease_id"] != lease {
		t.Fatalf("second wait = %v", again)
	}
	if st := r.status(id); st["phase"] != "live" || st["lease_id"] != lease {
		t.Fatalf("status while live = %v", st)
	}

	rel := offerData(t, r.caller("--json", "borrow", "release", "--request", id))
	if rel["released"] != true || rel["request_id"] != id || rel["outcome"] != "released" || rel["lease_id"] != lease {
		t.Fatalf("release = %v", rel)
	}
	if st := r.status(id); st["phase"] != "ended" || st["outcome"] != "released" {
		t.Fatalf("status after release = %v", st)
	}
	c = r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "1s")
	if e := r.errOf(c); e.Code != envelope.CodeLeaseExpired || e.Retryable {
		t.Fatalf("wait after release = %+v", e)
	}
	select {
	case <-provDone:
	case <-time.After(15 * time.Second):
		t.Fatal("the Provider session did not end after release")
	}
	waitFor(t, 5*time.Second, func() bool { return len(liveDetachedWorkers(t, r.deviceSlot)) == 0 })
	assertNoSecretsUnderDir(t, r.callState, rid, seed, webURL)
}

// TestBorrowDetachPendingOutcomes: release while pending cancels, a denial
// and a dead worker are told apart, and an unknown id is not_found.
func TestBorrowDetachPendingOutcomes(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 15 s")
	}
	r := newBorrowDetachRig(t)

	// Release while pending; $(...) shape for the timing.
	callEnv := []string{"HOME=" + r.callHome, "PATH=/usr/bin:/bin", "DEVICE_SLOT_STATE_DIR=" + r.callState}
	detachArgv := []string{r.deviceSlot, "--json", "borrow", "--broker", r.broker, "--detach", "--transport", "relay"}
	if out := captureDetached(t, "python", callEnv, detachArgv...); out != "" {
		id := asMap(t, parseJSONStrict(t, out, "")["data"])["request_id"].(string)
		if rel := offerData(t, r.caller("--json", "borrow", "release", "--request", id)); rel["outcome"] != "cancelled" {
			t.Fatalf("release of the python-captured request = %v", rel)
		}
	}
	out := captureDetached(t, "shell", callEnv, detachArgv...)
	pending := asMap(t, parseJSONStrict(t, out, "")["data"])
	id := pending["request_id"].(string)
	rel := offerData(t, r.caller("--json", "borrow", "release", "--request", id))
	if rel["outcome"] != "cancelled" || rel["confirmed"] != false {
		t.Fatalf("pending release = %v", rel)
	}
	if e := r.errOf(r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "1s")); e.Code != envelope.CodeLeaseExpired {
		t.Fatalf("wait after a pending release = %+v", e)
	}
	if c := r.caller("--json", "borrow", "release", "--request", id); c.code != 4 {
		t.Fatalf("second release = %d %s", c.code, c.stdout)
	}

	// Denied by the owner.
	d := r.detach()
	id = d["request_id"].(string)
	<-r.provide(d["web_url"].(string), lend.ActionDeny)
	c := r.caller("--json", "borrow", "wait", "--request", id, "--timeout", "10s")
	if e := r.errOf(c); e.Code != envelope.CodeLeaseNotApproved || c.code != 3 {
		t.Fatalf("wait after deny = %d %+v", c.code, e)
	}
	if st := r.status(id); st["outcome"] != "denied" {
		t.Fatalf("status after deny = %v", st)
	}

	// A SIGKILLed worker reads as worker_lost, not as an unknown id.
	d = r.detach()
	id = d["request_id"].(string)
	rec, ok, err := store.ReadBorrowRequest(r.callState, id)
	if err != nil || !ok || rec.PID <= 1 {
		t.Fatalf("request record = %+v %v %v", rec, ok, err)
	}
	_ = syscall.Kill(rec.PID, syscall.SIGKILL)
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(rec.PID) })
	if st := r.status(id); st["phase"] != "ended" || st["outcome"] != "worker_lost" {
		t.Fatalf("status after SIGKILL = %v", st)
	}
	unknown := "br-00000000000000ff"
	if c := r.caller("--json", "borrow", "status", "--request", unknown); c.code != 4 {
		t.Fatalf("unknown request = %d %s", c.code, c.stdout)
	}

	// SIGTERM while pending is a local cancel.
	d = r.detach()
	id = d["request_id"].(string)
	rec, _, _ = store.ReadBorrowRequest(r.callState, id)
	_ = syscall.Kill(rec.PID, syscall.SIGTERM)
	waitFor(t, 5*time.Second, func() bool { return !pidAlive(rec.PID) })
	if st := r.status(id); st["outcome"] != "cancelled" {
		t.Fatalf("status after SIGTERM = %v", st)
	}

	// Usage: --detach refuses a command, and text mode prints the handle.
	if c := r.caller("--json", "borrow", "--broker", r.broker, "--detach", "--", "true"); c.code != 2 {
		t.Fatalf("--detach -- <cmd> = %d %s", c.code, c.stdout)
	}
	txt := r.caller("--pretty", "borrow", "--broker", r.broker, "--detach", "--transport", "relay")
	if txt.code != 0 || !strings.Contains(txt.stdout, "/open#") || !strings.Contains(txt.stdout, "borrow wait --request br-") {
		t.Fatalf("text mode = %d %q %q", txt.code, txt.stdout, txt.stderr)
	}
}

// TestBorrowRequestReleaseWhileConnecting drives the request state machine
// directly: a release in the connecting phase cancels the run and replies
// only once the request has ended.
func TestBorrowRequestReleaseWhileConnecting(t *testing.T) {
	dir := shortCLIStateDir(t, "ds-brq-")
	ctx, cancel := context.WithCancel(context.Background())
	req, err := startBorrowRequest(dir, os.Getpid(), time.Now, cancel)
	if err != nil {
		t.Fatal(err)
	}
	req.connecting()
	go func() {
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		req.finish(envelope.New(envelope.CodeInternal, "cancelled while connecting"), false)
	}()
	start := time.Now()
	if confirmed := req.doRelease(); confirmed {
		t.Fatal("a release before live reported a host confirmation")
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("release replied before the request ended")
	}
	st, err := borrowRequestFromRecord(dir, req.id)
	if err != nil || st.Outcome != string(store.BorrowOutcomeCancelled) {
		t.Fatalf("record = %+v %v", st, err)
	}
}

// TestBorrowDetachUnpublished: a launcher whose stdout is closed never
// leaves a waiting offer behind; the record says not_published.
func TestBorrowDetachUnpublished(t *testing.T) {
	r := newBorrowDetachRig(t)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = pr.Close()
	cmd := exec.Command(r.deviceSlot, "--json", "borrow", "--broker", r.broker, "--detach", "--transport", "relay")
	cmd.Env = []string{"HOME=" + r.callHome, "PATH=/usr/bin:/bin", "DEVICE_SLOT_STATE_DIR=" + r.callState}
	cmd.Stdout = pw
	runErr := cmd.Run()
	_ = pw.Close()
	if runErr == nil {
		t.Fatal("the launcher reported success with a closed stdout")
	}
	waitFor(t, 5*time.Second, func() bool { return len(liveDetachedWorkers(t, r.deviceSlot)) == 0 })
	entries, _ := os.ReadDir(store.BorrowRequestsDir(r.callState))
	if len(entries) != 1 {
		t.Fatalf("request records = %v", entries)
	}
	id := strings.TrimSuffix(entries[0].Name(), ".json")
	waitFor(t, 3*time.Second, func() bool {
		rec, _, _ := store.ReadBorrowRequest(r.callState, id)
		return rec.Outcome == store.BorrowOutcomeUnpublished
	})
}
