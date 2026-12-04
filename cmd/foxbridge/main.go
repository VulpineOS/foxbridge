package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	backendpkg "github.com/VulpineOS/foxbridge/pkg/backend"
	"github.com/VulpineOS/foxbridge/pkg/backend/bidi"
	"github.com/VulpineOS/foxbridge/pkg/bridge"
	"github.com/VulpineOS/foxbridge/pkg/cdp"
	"github.com/VulpineOS/foxbridge/pkg/firefox"
	"github.com/VulpineOS/foxbridge/pkg/recording"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctorCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "replay" {
		os.Exit(runReplayCommand(os.Args[2:]))
	}

	port := flag.Int("port", 9222, "CDP WebSocket port")
	socket := flag.String("socket", "", "Unix-domain socket path for the CDP HTTP/WebSocket server")
	recordPath := flag.String("record", "", "Path to write a CDP wire recording as JSONL")
	binary := flag.String("binary", "", "Firefox/Camoufox binary path")
	headless := flag.Bool("headless", false, "Run headless")
	profile := flag.String("profile", "", "Firefox profile directory")
	backendMode := flag.String("backend", "juggler", "Backend protocol: juggler or bidi")
	bidiURL := flag.String("bidi-url", "", "BiDi WebSocket URL (for --backend bidi without launching Firefox)")
	bidiPort := flag.Int("bidi-port", 9223, "Port for BiDi WebSocket when auto-launching Firefox")
	// Camoufox can take well over 15s to open its BiDi port on a cold profile
	// (profile creation, first-run setup, font cache). The old hardcoded 15s
	// wait was the single most common "foxbridge failed to start" cause.
	bidiTimeout := flag.Int("bidi-timeout", 120, "Seconds to wait for the BiDi port to become available")
	verbose := flag.Bool("verbose", false, "Log every CDP request method and its result")
	deterministicTime := flag.Int64("deterministic-time", 0, "Base epoch in milliseconds for deterministic Date.now/performance.now injection")
	deterministicSeed := flag.Uint("deterministic-seed", 0, "Seed for deterministic Math.random/crypto.getRandomValues injection")
	// Identity overrides from camofox-agent.json. Without these, Firefox
	// inherits the host's locale and timezone (Egypt/Alexandria here), which
	// makes sites serve Arabic content and breaks scrapers expecting English.
	locale := flag.String("locale", "", "BCP-47 locale to emulate (e.g. en-US)")
	timezone := flag.String("timezone", "", "IANA timezone to emulate (e.g. America/New_York)")
	flag.Parse()

	var be backendpkg.Backend
	var proc *firefox.Process
	// bidiClient is kept in scope so the shutdown path can (a) detect that
	// the browser is really gone and (b) ask the browser to close instead
	// of leaving an orphan Firefox behind.
	var bidiClient *bidi.Client

	switch *backendMode {
	case "juggler":
		// Launch Firefox with Juggler pipe transport
		proc = firefox.New()
		err := proc.Start(firefox.Config{
			BinaryPath: *binary,
			Headless:   *headless,
			ProfileDir: *profile,
			ExtraArgs:  flag.Args(),
		})
		if err != nil {
			log.Fatalf("failed to start firefox: %v", err)
		}
		defer proc.Stop()
		log.Printf("firefox started with Juggler backend (PID %d)", proc.PID())
		be = proc.Client()

	case "bidi":
		if *bidiURL != "" {
			// Connect to an existing BiDi WebSocket
			transport, err := bidi.Dial(*bidiURL)
			if err != nil {
				log.Fatalf("failed to connect to BiDi endpoint %s: %v", *bidiURL, err)
			}
			client := bidi.NewClient(transport)
			defer client.Close()
			be = client
			log.Printf("connected to BiDi endpoint: %s", *bidiURL)
		} else {
			// Launch Firefox with BiDi WebSocket enabled and connect to it.
			proc = firefox.New()
			err := proc.Start(firefox.Config{
				BinaryPath: *binary,
				Headless:   *headless,
				ProfileDir: *profile,
				BiDiPort:   *bidiPort,
				ExtraArgs:  flag.Args(),
			})
			if err != nil {
				log.Fatalf("failed to start firefox: %v", err)
			}
			defer proc.Stop()

			// Wait for the BiDi WebSocket port to become available.
			addr := fmt.Sprintf("127.0.0.1:%d", *bidiPort)
			log.Printf("firefox started (PID %d), waiting for BiDi on %s...", proc.PID(), addr)
			if err := waitForPort(addr, time.Duration(*bidiTimeout)*time.Second); err != nil {
				log.Fatalf("BiDi port never became available: %v", err)
			}

			// Now that the browser is listening, resolve the PID of the
			// process that really owns it. On Windows the process we spawned
			// is only a launcher stub that has already exited.
			if pid := proc.ResolveBrowserPID(); pid > 0 {
				log.Printf("browser process is PID %d", pid)
			}

			// Get BiDi URL (auto-discovered from Firefox stderr, or fallback)
			wsURL := proc.BiDiURL()
			transport, err := bidi.Dial(wsURL)
			if err != nil {
				log.Fatalf("failed to connect to BiDi endpoint %s: %v", wsURL, err)
			}
			client := bidi.NewClient(transport)
			defer client.Close()
			be = client
			bidiClient = client
			log.Printf("connected to auto-discovered BiDi endpoint: %s", wsURL)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown backend: %s (use 'juggler' or 'bidi')\n", *backendMode)
		os.Exit(1)
	}

	// Create CDP session manager and server.
	sessions := cdp.NewSessionManager()

	var b *bridge.Bridge
	server := cdp.NewServer(*port, func(conn *cdp.Connection, msg *cdp.Message) {
		if *verbose {
			log.Printf("[cdp] id=%d method=%s session=%s", msg.ID, msg.Method, msg.SessionID)
		}
		b.HandleMessage(conn, msg)
	}, sessions)
	if *socket != "" {
		server.SetUnixSocket(*socket)
	}
	if *recordPath != "" {
		recorder, err := recording.NewRecorder(*recordPath)
		if err != nil {
			log.Fatalf("failed to create recorder: %v", err)
		}
		defer recorder.Close()
		server.SetRecorder(recorder)
	}

	// Create bridge and set up event subscriptions BEFORE enabling Browser.
	b = bridge.New(be, sessions, server, *backendMode == "bidi")
	if *deterministicTime != 0 || *deterministicSeed != 0 {
		b.SetDeterministicConfig(bridge.DeterministicConfig{
			TimeMS: *deterministicTime,
			Seed:   uint32(*deterministicSeed),
		})
	}
	b.SetupEventSubscriptions()

	// Enable Browser domain with attachToDefaultContext.
	enableParams, _ := json.Marshal(map[string]interface{}{
		"attachToDefaultContext": true,
	})
	_, err := be.Call("", "Browser.enable", enableParams)
	if err != nil {
		log.Fatalf("failed to enable Browser domain: %v", err)
	}

	// Apply the identity overrides AFTER Browser.enable: that call creates the
	// BiDi session, and emulation commands fail with "session does not exist"
	// if sent before it.
	if *locale != "" || *timezone != "" {
		identity := map[string]interface{}{}
		if *locale != "" {
			identity["locale"] = *locale
		}
		if *timezone != "" {
			identity["timezone"] = *timezone
		}
		identityRaw, _ := json.Marshal(identity)
		if _, err := be.Call("", "Browser.setIdentityOverrides", identityRaw); err != nil {
			log.Printf("could not apply identity overrides: %v", err)
		} else {
			log.Printf("identity: locale=%q timezone=%q", *locale, *timezone)
		}
	}

	// Start server in background.
	go func() {
		if err := server.Start(); err != nil {
			log.Fatalf("CDP server error: %v", err)
		}
	}()

	log.Printf("foxbridge CDP proxy listening on %s (backend: %s)", server.ListenDescription(), *backendMode)
	if *socket != "" {
		log.Printf("foxbridge unix-socket clients should use socketPath=%s with %s", *socket, server.BrowserWSURL())
	}
	if *recordPath != "" {
		log.Printf("foxbridge recording CDP traffic to %s", *recordPath)
	}
	if *deterministicTime != 0 || *deterministicSeed != 0 {
		log.Printf("foxbridge deterministic runtime enabled (time=%d seed=%d)", *deterministicTime, *deterministicSeed)
	}

	// Wait for signal or Firefox exit.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)

	// The shutdown trigger must reflect the *browser*, not the process we
	// happened to spawn.
	//
	// On Windows the Firefox/Camoufox binary is a launcher stub: it
	// re-executes the real browser as a child process and then exits
	// immediately. Waiting on that stub would tear the bridge down while
	// the browser is still running and perfectly usable. The BiDi socket
	// closing is the only reliable "the browser is gone" signal, so in BiDi
	// mode we watch the transport instead of the process.
	done := make(chan struct{})
	if bidiClient != nil {
		go func() {
			<-bidiClient.Done()
			close(done)
		}()
	} else if proc != nil {
		go func() {
			proc.Wait()
			close(done)
		}()
	}

	select {
	case <-sig:
		log.Println("shutting down...")
	case <-done:
		log.Println("firefox exited")
	}

	// Ask the browser to close itself so no orphan Firefox is left behind.
	// On Windows the spawned stub is already gone, so killing it would not
	// close the real browser.
	if bidiClient != nil {
		if _, err := be.Call("", "Browser.close", nil); err != nil {
			log.Printf("browser close failed: %v", err)
		}
		// Give the browser a moment to exit on its own.
		time.Sleep(500 * time.Millisecond)
	}
}

// waitForPort polls a TCP address until it accepts connections or the timeout expires.
func waitForPort(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for %s after %v", addr, timeout)
}
