package isolation_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/loaful/device-slot/internal/adbproto"
	"github.com/loaful/device-slot/internal/envelope"
	"github.com/loaful/device-slot/internal/isolation"
)

func shortTmp(t *testing.T, prefix string) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func realDial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, addr)
}

func startAcceptingListener(t *testing.T, network, addr string) net.Listener {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln
}

// TestIsolation verifies DONE WHEN (g) and S2-04: the second-tenant isolation
// probe detects an exposed AF_UNIX socket, an exposed loopback TCP port, and an
// outbound reverse dial into another tenant's server; each executor profile
// enables strictly what it proved; and dead endpoints, cancelled/timed-out
// contexts, missing tenant dialers, or non-loopback TCP endpoints fail closed.
func TestIsolation(t *testing.T) {
	ctx := context.Background()

	sockDir := shortTmp(t, "iso-*")
	sockPath := filepath.Join(sockDir, "adb.sock")
	_ = startAcceptingListener(t, "unix", sockPath)
	t1TCP := startAcceptingListener(t, "tcp", "127.0.0.1:0")
	t2TCP := startAcceptingListener(t, "tcp", "127.0.0.1:0")

	refuseDial := func(_ context.Context, network, addr string) (net.Conn, error) {
		return nil, isolation.NewEndpointRefusal(network, addr, "EACCES/ECONNREFUSED", syscall.EACCES)
	}

	// 1. All three exposed (same UID + shared loopback):
	//    positive controls succeed AND cross-tenant dials succeed -> all three
	//    exposures detected and TrustUnverified derived.
	repExposed, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
		Executor:              "shared-host",
		TestedBy:              "ops-1",
		Tenant1SocketPath:     sockPath,
		Tenant1SelfDialUnix:   realDial,
		Tenant2DialUnix:       realDial,
		Tenant1LoopbackAddr:   t1TCP.Addr().String(),
		Tenant1SelfDialTCP:    realDial,
		Tenant2DialTCP:        realDial,
		Tenant2ServerAddr:     t2TCP.Addr().String(),
		Tenant2SelfDialTCP:    realDial,
		Tenant1ReverseDialTCP: realDial,
	})
	if err != nil {
		t.Fatalf("RunSecondTenantProbe exposed: %v", err)
	}
	if repExposed.InboundSocketIsolated || repExposed.InboundLoopbackIsolated || repExposed.OutboundReverseIsolated {
		t.Fatalf("expected all three exposed probes to report Isolated=false, got %+v", repExposed)
	}
	if got := isolation.DeriveTrust(repExposed); got != isolation.TrustUnverified {
		t.Fatalf("DeriveTrust(exposed) = %q, want unverified", got)
	}
	if _, err := isolation.EffectiveCapabilities(isolation.DeriveTrust(repExposed), adbproto.ProfileFull, nil, false); err == nil || envelope.As(err).Code != envelope.CodeExecutorIsolationUnverified {
		t.Fatalf("unverified caps = %v, want executor_isolation_unverified", err)
	}

	// 2. Socket isolated, inbound loopback exposed, outbound reverse blocked -> TrustDistinctUID.
	repDistinctIn, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
		Executor:              "distinct-uid-in",
		TestedBy:              "ops-1",
		Tenant1SocketPath:     sockPath,
		Tenant1SelfDialUnix:   realDial,
		Tenant2DialUnix:       refuseDial,
		Tenant1LoopbackAddr:   t1TCP.Addr().String(),
		Tenant1SelfDialTCP:    realDial,
		Tenant2DialTCP:        realDial, // exposed!
		Tenant2ServerAddr:     t2TCP.Addr().String(),
		Tenant2SelfDialTCP:    realDial,
		Tenant1ReverseDialTCP: refuseDial,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !repDistinctIn.InboundSocketIsolated || repDistinctIn.InboundLoopbackIsolated || !repDistinctIn.OutboundReverseIsolated {
		t.Fatalf("unexpected distinct-in probe flags: %+v", repDistinctIn)
	}
	if got := isolation.DeriveTrust(repDistinctIn); got != isolation.TrustDistinctUID {
		t.Fatalf("DeriveTrust(distinct-in) = %q, want distinct_uid", got)
	}

	// 3. Socket & inbound loopback isolated, BUT outbound reverse dial reaches tenant 2's server ->
	//    MUST STILL cap at TrustDistinctUID so reverse stays disabled!
	repDistinctOut, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
		Executor:              "distinct-uid-out",
		TestedBy:              "ops-1",
		Tenant1SocketPath:     sockPath,
		Tenant1SelfDialUnix:   realDial,
		Tenant2DialUnix:       refuseDial,
		Tenant1LoopbackAddr:   t1TCP.Addr().String(),
		Tenant1SelfDialTCP:    realDial,
		Tenant2DialTCP:        refuseDial,
		Tenant2ServerAddr:     t2TCP.Addr().String(),
		Tenant2SelfDialTCP:    realDial,
		Tenant1ReverseDialTCP: realDial, // exposed!
	})
	if err != nil {
		t.Fatal(err)
	}
	if !repDistinctOut.InboundSocketIsolated || !repDistinctOut.InboundLoopbackIsolated || repDistinctOut.OutboundReverseIsolated {
		t.Fatalf("unexpected distinct-out probe flags: %+v", repDistinctOut)
	}
	if got := isolation.DeriveTrust(repDistinctOut); got != isolation.TrustDistinctUID {
		t.Fatalf("DeriveTrust(distinct-out) = %q, want distinct_uid", got)
	}
	capsDistinct, err := isolation.EffectiveCapabilities(isolation.TrustDistinctUID, adbproto.ProfileFull, nil, false)
	if err != nil {
		t.Fatalf("EffectiveCapabilities(distinct_uid, full): %v", err)
	}
	if capsDistinct.AllowForward || capsDistinct.AllowReverse {
		t.Fatalf("distinct_uid must refuse TCP forward and reverse: %+v", capsDistinct)
	}
	if _, err := isolation.EffectiveCapabilities(isolation.TrustDistinctUID, adbproto.ProfileH5, []string{"com.example.app"}, false); err == nil || envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("distinct_uid H5 = %v, want capability_not_trusted", err)
	}

	// 4. All three positive controls succeed AND all three cross-tenant probes refused -> TrustIsolatedNetwork.
	repIso, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
		Executor:              "isolated-net",
		TestedBy:              "ops-1",
		Tenant1SocketPath:     sockPath,
		Tenant1SelfDialUnix:   realDial,
		Tenant2DialUnix:       refuseDial,
		Tenant1LoopbackAddr:   t1TCP.Addr().String(),
		Tenant1SelfDialTCP:    realDial,
		Tenant2DialTCP:        refuseDial,
		Tenant2ServerAddr:     t2TCP.Addr().String(),
		Tenant2SelfDialTCP:    realDial,
		Tenant1ReverseDialTCP: refuseDial,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !repIso.InboundSocketIsolated || !repIso.InboundLoopbackIsolated || !repIso.OutboundReverseIsolated {
		t.Fatalf("expected all isolated=true, got %+v", repIso)
	}
	if got := isolation.DeriveTrust(repIso); got != isolation.TrustIsolatedNetwork {
		t.Fatalf("DeriveTrust(isolated) = %q, want isolated_network", got)
	}
	capsIsoFull, err := isolation.EffectiveCapabilities(isolation.TrustIsolatedNetwork, adbproto.ProfileFull, nil, false)
	if err != nil || !capsIsoFull.AllowForward || !capsIsoFull.AllowReverse || capsIsoFull.DenyDevTools {
		t.Fatalf("isolated_network full caps = (%+v, %v)", capsIsoFull, err)
	}
	capsIsoH5, err := isolation.EffectiveCapabilities(isolation.TrustIsolatedNetwork, adbproto.ProfileH5, []string{"com.example.app"}, true)
	if err != nil || !capsIsoH5.AllowForward || !capsIsoH5.AllowReverse || !capsIsoH5.AllowChromeDevTools || len(capsIsoH5.EnrolledPackages) != 1 {
		t.Fatalf("isolated_network h5 caps = (%+v, %v)", capsIsoH5, err)
	}

	// 5. ValidateReport rejects over-claiming isolated_network from a distinct_uid report.
	if err := isolation.ValidateReport(&repDistinctOut, "distinct-uid-out", isolation.TrustIsolatedNetwork); err == nil || envelope.As(err).Code != envelope.CodeExecutorIsolationUnverified {
		t.Fatalf("ValidateReport overclaim = %v, want executor_isolation_unverified", err)
	}

	// 6. shared_uid caps refuse forward, reverse, DevTools, H5, and mark NonRenewable.
	capsShared, err := isolation.EffectiveCapabilities(isolation.TrustSharedUID, adbproto.ProfileFull, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if capsShared.AllowForward || capsShared.AllowReverse || !capsShared.DenyDevTools || !capsShared.NonRenewable {
		t.Fatalf("shared_uid full caps must disable forward/reverse/devtools and set non_renewable: %+v", capsShared)
	}
	if _, err := isolation.EffectiveCapabilities(isolation.TrustSharedUID, adbproto.ProfileH5, []string{"com.example.app"}, false); err == nil || envelope.As(err).Code != envelope.CodeCapabilityNotTrusted {
		t.Fatalf("shared_uid h5 = %v, want capability_not_trusted", err)
	}
	allowed, refused := isolation.DescribeRights(capsShared, isolation.TrustSharedUID)
	if !strings.Contains(strings.Join(allowed, ","), "shell") || !strings.Contains(strings.Join(refused, ","), "chrome_devtools") || !strings.Contains(strings.Join(refused, ","), "webview_devtools") {
		t.Fatalf("unexpected DescribeRights(shared_uid): allowed=%v refused=%v", allowed, refused)
	}

	// 7. S2-04: Dead endpoints MUST fail positive control (never false-positive isolated).
	t.Run("DeadEndpointsFailClosed", func(t *testing.T) {
		deadLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		deadAddr := deadLn.Addr().String()
		_ = deadLn.Close()

		rep, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:              "dead-endpoints",
			TestedBy:              "ops-1",
			Tenant1SocketPath:     filepath.Join(sockDir, "nonexistent.sock"),
			Tenant1SelfDialUnix:   realDial,
			Tenant2DialUnix:       refuseDial,
			Tenant1LoopbackAddr:   deadAddr,
			Tenant1SelfDialTCP:    realDial,
			Tenant2DialTCP:        refuseDial,
			Tenant2ServerAddr:     deadAddr,
			Tenant2SelfDialTCP:    realDial,
			Tenant1ReverseDialTCP: refuseDial,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rep.InboundSocketIsolated || rep.InboundLoopbackIsolated || rep.OutboundReverseIsolated {
			t.Fatalf("dead endpoints must fail positive controls, got %+v", rep)
		}
		if isolation.DeriveTrust(rep) != isolation.TrustUnverified {
			t.Fatalf("dead endpoints must derive unverified, got %q", isolation.DeriveTrust(rep))
		}
	})

	// 8. S2-04: Cancelled context or timed-out dialer MUST fail closed (never certify isolation).
	t.Run("CancellationAndTimeoutFailClosed", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := isolation.RunSecondTenantProbe(canceledCtx, isolation.ProbeConfig{
			Executor:              "canceled-probe",
			TestedBy:              "ops-1",
			Tenant1SocketPath:     sockPath,
			Tenant1SelfDialUnix:   realDial,
			Tenant2DialUnix:       realDial,
			Tenant1LoopbackAddr:   t1TCP.Addr().String(),
			Tenant1SelfDialTCP:    realDial,
			Tenant2DialTCP:        realDial,
			Tenant2ServerAddr:     t2TCP.Addr().String(),
			Tenant2SelfDialTCP:    realDial,
			Tenant1ReverseDialTCP: realDial,
		}); envelope.As(err).Code != envelope.CodeExecutorIsolationUnverified {
			t.Fatalf("canceled probe expected executor_isolation_unverified, got %v", err)
		}

		timeoutDial := func(pctx context.Context, _, _ string) (net.Conn, error) {
			<-pctx.Done()
			return nil, pctx.Err()
		}
		repTO, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:              "timeout-probe",
			TestedBy:              "ops-1",
			Timeout:               30 * time.Millisecond,
			Tenant1SocketPath:     sockPath,
			Tenant1SelfDialUnix:   realDial,
			Tenant2DialUnix:       timeoutDial,
			Tenant1LoopbackAddr:   t1TCP.Addr().String(),
			Tenant1SelfDialTCP:    realDial,
			Tenant2DialTCP:        timeoutDial,
			Tenant2ServerAddr:     t2TCP.Addr().String(),
			Tenant2SelfDialTCP:    realDial,
			Tenant1ReverseDialTCP: timeoutDial,
		})
		if err != nil {
			t.Fatalf("timeout probe returned err=%v", err)
		}
		if repTO.InboundSocketIsolated || repTO.InboundLoopbackIsolated || repTO.OutboundReverseIsolated {
			t.Fatalf("timed-out cross-tenant dials must be inconclusive (Isolated=false), got %+v", repTO)
		}
	})

	// 9. S2-04: Missing tenant-side dialers MUST fail closed (never fall back to local dial).
	t.Run("MissingTenantDialersFailClosed", func(t *testing.T) {
		repMissingCross, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:            "missing-cross",
			TestedBy:            "ops-1",
			Tenant1SocketPath:   sockPath,
			Tenant1SelfDialUnix: realDial,
			Tenant1LoopbackAddr: t1TCP.Addr().String(),
			Tenant1SelfDialTCP:  realDial,
			Tenant2ServerAddr:   t2TCP.Addr().String(),
			Tenant2SelfDialTCP:  realDial,
		})
		if err != nil {
			t.Fatal(err)
		}
		if repMissingCross.InboundSocketIsolated || repMissingCross.InboundLoopbackIsolated || repMissingCross.OutboundReverseIsolated {
			t.Fatalf("missing cross-tenant dialers must fail closed, got %+v", repMissingCross)
		}

		repMissingSelf, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:              "missing-self",
			TestedBy:              "ops-1",
			Tenant1SocketPath:     sockPath,
			Tenant2DialUnix:       refuseDial,
			Tenant1LoopbackAddr:   t1TCP.Addr().String(),
			Tenant2DialTCP:        refuseDial,
			Tenant2ServerAddr:     t2TCP.Addr().String(),
			Tenant1ReverseDialTCP: refuseDial,
		})
		if err != nil {
			t.Fatal(err)
		}
		if repMissingSelf.InboundSocketIsolated || repMissingSelf.InboundLoopbackIsolated || repMissingSelf.OutboundReverseIsolated {
			t.Fatalf("missing owning-tenant positive-control dialers must fail closed, got %+v", repMissingSelf)
		}
	})

	// 10. S2-04: Non-loopback or malformed TCP endpoints MUST fail closed.
	t.Run("NonLoopbackTCPFailClosed", func(t *testing.T) {
		repNonLoop, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:              "non-loopback",
			TestedBy:              "ops-1",
			Tenant1SocketPath:     sockPath,
			Tenant1SelfDialUnix:   realDial,
			Tenant2DialUnix:       refuseDial,
			Tenant1LoopbackAddr:   "192.0.2.10:8080",
			Tenant1SelfDialTCP:    realDial,
			Tenant2DialTCP:        refuseDial,
			Tenant2ServerAddr:     "example.com:8080",
			Tenant2SelfDialTCP:    realDial,
			Tenant1ReverseDialTCP: refuseDial,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !repNonLoop.InboundSocketIsolated || repNonLoop.InboundLoopbackIsolated || repNonLoop.OutboundReverseIsolated {
			t.Fatalf("non-loopback TCP addresses must fail closed, got %+v", repNonLoop)
		}
		if isolation.DeriveTrust(repNonLoop) != isolation.TrustDistinctUID {
			t.Fatalf("non-loopback TCP must not certify isolated_network, got %q", isolation.DeriveTrust(repNonLoop))
		}
	})

	// 11. S2-04: Non-dial runner, transport, SSH, or wrong-target errors MUST be
	//     treated as inconclusive (fail closed -> TrustUnverified), NEVER as
	//     active endpoint refusal, even when every positive control succeeds!
	t.Run("RunnerExecutionAndTransportFailuresFailClosed", func(t *testing.T) {
		cases := []struct {
			name string
			dial func(context.Context, string, string) (net.Conn, error)
		}{
			{
				name: "untyped_ssh_failure",
				dial: func(_ context.Context, _, _ string) (net.Conn, error) {
					return nil, errors.New("ssh: handshake failed: remote host closed connection")
				},
			},
			{
				name: "runner_binary_missing",
				dial: func(_ context.Context, _, _ string) (net.Conn, error) {
					return nil, errors.New("docker exec: binary not found in PATH")
				},
			},
			{
				name: "wrong_target_op_error_ssh_bastion_refused",
				dial: func(_ context.Context, _, _ string) (net.Conn, error) {
					// Simulates SSH runner failing to connect to 10.0.0.5:22 (ECONNREFUSED),
					// NOT a refusal on the probed loopback/unix endpoint.
					return nil, &net.OpError{
						Op:   "dial",
						Net:  "tcp",
						Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.5"), Port: 22},
						Err:  &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED},
					}
				},
			},
			{
				name: "mismatched_endpoint_refusal_target",
				dial: func(_ context.Context, network, _ string) (net.Conn, error) {
					return nil, isolation.NewEndpointRefusal(network, "127.0.0.1:1", "wrong port", syscall.ECONNREFUSED)
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rep, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
					Executor:              "runner-err-" + tc.name,
					TestedBy:              "ops-1",
					Tenant1SocketPath:     sockPath,
					Tenant1SelfDialUnix:   realDial,
					Tenant2DialUnix:       tc.dial,
					Tenant1LoopbackAddr:   t1TCP.Addr().String(),
					Tenant1SelfDialTCP:    realDial,
					Tenant2DialTCP:        tc.dial,
					Tenant2ServerAddr:     t2TCP.Addr().String(),
					Tenant2SelfDialTCP:    realDial,
					Tenant1ReverseDialTCP: tc.dial,
				})
				if err != nil {
					t.Fatalf("RunSecondTenantProbe (%s): %v", tc.name, err)
				}
				if rep.InboundSocketIsolated || rep.InboundLoopbackIsolated || rep.OutboundReverseIsolated {
					t.Fatalf("runner failure %s must fail closed (all Isolated=false), got %+v", tc.name, rep)
				}
				if got := isolation.DeriveTrust(rep); got != isolation.TrustUnverified {
					t.Fatalf("runner failure %s must certify TrustUnverified, got %q", tc.name, got)
				}
				for _, ch := range rep.Details {
					if !strings.Contains(ch.Detail, "inconclusive") {
						t.Fatalf("check %s detail should explain inconclusive failure, got %q", ch.Name, ch.Detail)
					}
				}
			})
		}
	})

	// 12. S2-04: Genuine kernel *net.OpError dial refusals targeting the exact
	//     probed endpoint (e.g. ENOENT/EACCES on unix socket, ECONNREFUSED on
	//     isolated loopback port) qualify as verified endpoint refusals.
	t.Run("RealKernelDialRefusalQualifies", func(t *testing.T) {
		closedLn1, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr1 := closedLn1.Addr().String()
		_ = closedLn1.Close()

		closedLn2, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		closedAddr2 := closedLn2.Addr().String()
		_ = closedLn2.Close()

		missingSock := filepath.Join(shortTmp(t, "iso-miss-*"), "hidden.sock")

		// Positive controls use realDial against live listeners, while cross-tenant
		// dials invoke real net.Dialer against kernel-refused endpoints carrying the
		// exact probed (network, addr) in *net.OpError (simulating mount/net ns).
		repKernel, err := isolation.RunSecondTenantProbe(ctx, isolation.ProbeConfig{
			Executor:            "kernel-ns",
			TestedBy:            "ops-1",
			Tenant1SocketPath:   missingSock,
			Tenant1SelfDialUnix: func(c context.Context, _, _ string) (net.Conn, error) { return realDial(c, "unix", sockPath) },
			Tenant2DialUnix:     realDial, // real kernel ENOENT on missingSock
			Tenant1LoopbackAddr: closedAddr1,
			Tenant1SelfDialTCP: func(c context.Context, _, _ string) (net.Conn, error) {
				return realDial(c, "tcp", t1TCP.Addr().String())
			},
			Tenant2DialTCP:    realDial, // real kernel ECONNREFUSED on closedAddr1
			Tenant2ServerAddr: closedAddr2,
			Tenant2SelfDialTCP: func(c context.Context, _, _ string) (net.Conn, error) {
				return realDial(c, "tcp", t2TCP.Addr().String())
			},
			Tenant1ReverseDialTCP: realDial, // real kernel ECONNREFUSED on closedAddr2
		})
		if err != nil {
			t.Fatalf("RunSecondTenantProbe kernel refusal: %v", err)
		}
		if !repKernel.InboundSocketIsolated || !repKernel.InboundLoopbackIsolated || !repKernel.OutboundReverseIsolated {
			t.Fatalf("genuine kernel dial refusals should certify isolation, got %+v", repKernel)
		}
		if got := isolation.DeriveTrust(repKernel); got != isolation.TrustIsolatedNetwork {
			t.Fatalf("DeriveTrust(kernel-ns) = %q, want isolated_network", got)
		}
	})
}
