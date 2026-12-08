package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/loaful/device-slot/internal/broker"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/registry"
	"github.com/loaful/device-slot/internal/relayproto"
	"github.com/loaful/device-slot/internal/sanitize"
)

func resolveBrokerURL(env *registry.Env, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env != nil && env.Getenv != nil {
		return strings.TrimSpace(env.Getenv("DEVICE_SLOT_BROKER"))
	}
	return ""
}

func resolveApprover(env *registry.Env, explicit string) string {
	if explicit != "" {
		return explicit
	}
	if env != nil && env.Getenv != nil {
		for _, k := range []string{"DEVICE_SLOT_OWNER", "USER", "LOGNAME"} {
			if v := sanitize.SanitizeEnvOwner(strings.TrimSpace(env.Getenv(k))); v != "" {
				return v
			}
		}
	}
	return "host-owner"
}

func brokerGroups() []registry.Group {
	return []registry.Group{
		{Name: "broker", Summary: "routing-only WebSocket relay broker for click-to-lend: serve or inspect status"},
	}
}

func brokerVerbs(program string) []*registry.Verb {
	return []*registry.Verb{
		{
			Path:       []string{"broker", "serve"},
			Summary:    "run the routing-only WebSocket relay broker on a single HTTP path prefix (zero lease authority)",
			Mutating:   false,
			Idempotent: true,
			Flags: []registry.Flag{
				{Name: "listen", Kind: registry.FlagString, Input: sanitize.Addr, Default: "127.0.0.1:8080", Help: "TCP listen address (e.g. 127.0.0.1:8080)"},
				{Name: "path-prefix", Kind: registry.FlagString, Input: sanitize.Path, Default: "/slot", Help: "URL path prefix served behind a reverse proxy (e.g. /slot)"},
				{Name: "broker-id", Kind: registry.FlagString, Input: sanitize.ID, Help: "optional broker instance identifier"},
				{Name: "dry-run", Kind: registry.FlagBool, Help: "preview listen address and path prefix without binding a socket"},
			},
			Guardrails: []string{
				"routing-only: relays opaque TLS/AEAD frames for /v1/lend and /v1/data and holds zero lease-minting authority",
				"disables WebSocket permessage-deflate compression on all endpoints",
				"runs until SIGINT or SIGTERM and drains live connections on exit",
			},
			Examples: []string{
				program + " broker serve --listen 127.0.0.1:8080 --path-prefix /slot",
				program + " broker serve --dry-run",
			},
			Run:  runBrokerServe,
			Text: textBrokerServe,
		},
		{
			Path:         []string{"broker", "status"},
			Summary:      "inspect active data and lend channels on a broker",
			GroupDefault: true,
			Mutating:     false,
			Flags: []registry.Flag{
				{Name: "broker", Kind: registry.FlagString, Input: sanitize.URL, Help: "broker base URL (or set DEVICE_SLOT_BROKER)"},
			},
			Guardrails: []string{
				"read-only: performs a single GET /v1/status request and writes nothing to disk",
			},
			Examples: []string{
				program + " broker status --broker https://relay.example.com/slot",
			},
			Run:  runBrokerStatus,
			Text: textBrokerStatus,
		},
	}
}

type brokerServeInfo struct {
	ListenAddr string `json:"listen"`
	HTTPURL    string `json:"http_url"`
	WSURL      string `json:"ws_url"`
	PathPrefix string `json:"path_prefix"`
	BrokerID   string `json:"broker_id"`
	DryRun     bool   `json:"dry_run,omitempty"`
}

func runBrokerServe(env *registry.Env, in registry.Input) (registry.Result, error) {
	listenAddr := in.Str("listen")
	prefix := in.Str("path-prefix")
	brokerID := in.Str("broker-id")
	if brokerID == "" {
		brokerID = "brk-local"
	}
	if !strings.HasPrefix(prefix, "/") {
		prefix = "/" + prefix
	}
	prefix = strings.TrimRight(prefix, "/")
	if prefix == "" {
		prefix = "/slot"
	}
	if in.Bool("dry-run") {
		return ok(brokerServeInfo{
			ListenAddr: listenAddr,
			HTTPURL:    "http://" + listenAddr + prefix,
			WSURL:      "ws://" + listenAddr + prefix,
			PathPrefix: prefix,
			BrokerID:   brokerID,
			DryRun:     true,
		})
	}

	bs, err := broker.NewServer(broker.Config{
		BrokerID:   brokerID,
		PathPrefix: prefix,
		Now:        env.Now,
	})
	if err != nil {
		return registry.Result{}, err
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInternal, "listen broker %s: %v", listenAddr, err)
	}
	httpSrv := &http.Server{
		Handler:           bs.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			errCh <- serr
		}
		close(errCh)
	}()

	actualAddr := ln.Addr().String()
	info := brokerServeInfo{
		ListenAddr: actualAddr,
		HTTPURL:    "http://" + actualAddr + prefix,
		WSURL:      "ws://" + actualAddr + prefix,
		PathPrefix: prefix,
		BrokerID:   brokerID,
	}
	meta := envelope.MetaFor("broker.serve", env.Now(), true)
	meta.TraceID = env.TraceID
	envelope.Write(env.Streams, env.Format, envelope.Response{Data: info, Meta: meta}, textBrokerServe)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, unix.SIGINT, unix.SIGTERM)
	defer signal.Stop(sigCh)

	select {
	case <-sigCh:
	case serr := <-errCh:
		if serr != nil {
			_ = bs.Close(context.Background())
			return registry.Result{}, envelope.New(envelope.CodeInternal, "broker serve error: %v", serr)
		}
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = bs.Close(shutCtx)
	_ = httpSrv.Shutdown(shutCtx)
	exitCode := 0
	return registry.Result{RawExit: &exitCode}, nil
}

func textBrokerServe(d any) string {
	info := d.(brokerServeInfo)
	if info.DryRun {
		return fmt.Sprintf("dry-run broker serve on %s prefix=%s id=%s", info.ListenAddr, info.PathPrefix, info.BrokerID)
	}
	return fmt.Sprintf("broker serving %s (%s) id=%s", info.WSURL, info.HTTPURL, info.BrokerID)
}

func runBrokerStatus(env *registry.Env, in registry.Input) (registry.Result, error) {
	brokerURL := resolveBrokerURL(env, in.Str("broker"))
	if brokerURL == "" {
		return registry.Result{}, registry.UsageFor(env.Program, []string{"broker", "status"}, "--broker (or DEVICE_SLOT_BROKER) is required")
	}
	base, err := relayproto.NormalizeHTTPURL(brokerURL)
	if err != nil {
		return registry.Result{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/status", nil)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeInvalidInput, "build broker status request: %v", err)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeBrokerUnreachable, "query broker status: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return registry.Result{}, envelope.New(envelope.CodeBrokerUnreachable, "read broker status response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return registry.Result{}, envelope.New(envelope.CodeBrokerUnreachable, "broker status HTTP %d", resp.StatusCode)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return registry.Result{}, envelope.New(envelope.CodeBrokerUnreachable, "decode broker status response: %v", err)
	}
	okVal, _ := doc["ok"].(bool)
	rawData, hasData := doc["data"]
	data, okData := rawData.(map[string]any)
	if !okVal || (hasData && rawData != nil && !okData) {
		return registry.Result{}, envelope.New(envelope.CodeBrokerUnreachable, "decode broker status response: invalid envelope")
	}
	return ok(data)
}

func textBrokerStatus(d any) string {
	m, _ := d.(map[string]any)
	raw, _ := json.Marshal(m)
	return "broker status: " + string(raw)
}
