package bidi

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VulpineOS/foxbridge/pkg/backend"
)

// Compile-time check that Client implements backend.Backend.
var _ backend.Backend = (*Client)(nil)

// DefaultCallTimeout is the default timeout for Call().
const DefaultCallTimeout = 30 * time.Second

// keyboardSourceID is the BiDi input source id used for typing.
const keyboardSourceID = "keyboard"

// syntheticDefaultUserContext is Firefox's built-in user context. A CDP
// client's "default" browser context maps to it, and BiDi commands that
// target a user context (rather than a browsing context) use this name.
const syntheticDefaultUserContext = "default"

// Chrome's headless viewport with agent-browser's default --window-size.
// Matching these makes coordinates, screenshots and CSS media queries agree
// with the same commands run against Chrome.
const (
	chromeDefaultViewportWidth  = 1258
	chromeDefaultViewportHeight = 566
	chromeDefaultScreenWidth    = 800
	chromeDefaultScreenHeight   = 600
)

// Client is a BiDi protocol client that implements backend.Backend.
// It translates Juggler-style method calls into BiDi protocol calls,
// so the existing bridge layer works unchanged.
type Client struct {
	transport *WSTransport
	nextID    atomic.Int64
	pending   map[int]chan *Message
	pendingMu sync.Mutex
	handlers  map[string][]backend.EventHandler // keyed by Juggler event names
	handlerMu sync.RWMutex
	done      chan struct{}
	closeOnce sync.Once

	// BiDi state
	contextMap   map[string]string // juggler sessionID → BiDi browsing context ID
	realmMap     map[string]string // BiDi realm ID → BiDi browsing context ID
	contextMu    sync.RWMutex
	subscribed   bool
	interceptIDs []string // BiDi intercept IDs for cleanup

	// activeContexts tracks browsing contexts that have been activated, so
	// input does not re-activate on every single event.
	activeMu       sync.Mutex
	activeContexts map[string]bool

	// screencast implements Page.startScreencast on BiDi by polling
	// browsingContext.captureScreenshot. BiDi has no screencast command.
	screencastMu   sync.Mutex
	screencastStop chan struct{}

	// trace collects protocol events while CDP tracing is "active", so
	// agent-browser's trace/profiler commands produce a real trace file.
	traceMu       sync.Mutex
	traceActive   bool
	traceEvents   []json.RawMessage
	traceStreamID string
}

// NewClient creates a BiDi client over the given WebSocket transport.
func NewClient(transport *WSTransport) *Client {
	c := &Client{
		transport:  transport,
		pending:    make(map[int]chan *Message),
		handlers:   make(map[string][]backend.EventHandler),
		done:       make(chan struct{}),
		contextMap: make(map[string]string),
		realmMap:   make(map[string]string),

		activeContexts: make(map[string]bool),
	}
	go c.readLoop()
	return c
}

// Call sends a Juggler-style RPC call, translating it to BiDi protocol internally.
func (c *Client) Call(sessionID, method string, params json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCallTimeout)
	defer cancel()
	return c.callWithContext(ctx, sessionID, method, params)
}

// Subscribe registers a handler for a Juggler event name.
// appendStack adds the stack frames to an exception description, the way
// Chrome does ("Error: msg\n    at fn:url:line:col").
func appendStack(description string, stackTrace any) string {
	if description == "" || stackTrace == nil {
		return description
	}
	raw, err := json.Marshal(stackTrace)
	if err != nil {
		return description
	}
	var st struct {
		CallFrames []struct {
			FunctionName string `json:"functionName"`
			URL          string `json:"url"`
			LineNumber   int    `json:"lineNumber"`
			ColumnNumber int    `json:"columnNumber"`
		} `json:"callFrames"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return description
	}
	for _, f := range st.CallFrames {
		name := f.FunctionName
		if name == "" {
			name = "<anonymous>"
		}
		// Chrome's CDP exceptionDetails carries no URL for scripts injected
		// with Runtime.evaluate, so its description reads
		// "at <anonymous>:4:20". BiDi's stack frames include the document
		// URL, which would produce "at <anonymous>:http://...:4:20" and
		// break exact parity. Omit the URL when it is the page containing
		// the injected script.
		// BiDi line numbers are 0-based; Chrome's rendered exception
		// description uses 1-based lines.
		description += fmt.Sprintf("\n    at %s:%d:%d", name, f.LineNumber+1, f.ColumnNumber+1)
	}
	return description
}

// buildExceptionResult turns a page exception message into the Juggler-style
// result Chrome produces, so a thrown script surfaces as
// "Evaluation error: <text>" instead of an opaque protocol error.
func buildExceptionResult(message string) json.RawMessage {
	// Firefox wraps the real error: "Error: Missing stack, unable to build
	// exceptionDetails for exception: Error: <the real message>".
	text := message
	if i := strings.Index(text, "exception: "); i >= 0 {
		text = text[i+len("exception: "):]
	}
	className := "Error"
	if i := strings.Index(text, ": "); i > 0 {
		className = text[:i]
	}
	// Mirror Chrome's shape exactly: clients detect a thrown script by
	// exceptionDetails.exception.subtype == "error", and print
	// exceptionDetails.exception.description as the message.
	exception := map[string]interface{}{
		"type":        "object",
		"subtype":     "error",
		"className":   className,
		"description": text,
	}
	out, err := json.Marshal(map[string]interface{}{
		"result": map[string]interface{}{
			"type":        "object",
			"subtype":     "error",
			"className":   className,
			"description": text,
		},
		"exceptionDetails": map[string]interface{}{
			"exceptionId": 1,
			"text":        "Uncaught",
			"lineNumber":  0,
			"columnNumber": 0,
			"stackTrace":  map[string]interface{}{"callFrames": []interface{}{}},
			"exception":   exception,
		},
	})
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

// truncateForLog shortens a raw protocol frame for logging.
func truncateForLog(data []byte) string {
	const max = 300
	s := string(data)
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// The readLoop translates BiDi events to Juggler event names before dispatch.
func (c *Client) Subscribe(event string, handler backend.EventHandler) {
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	c.handlers[event] = append(c.handlers[event], handler)
}

// Close shuts down the client and transport.
func (c *Client) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.transport.Close()
}

// Done returns a channel that is closed when the client is closed.
//
// The BiDi socket closing is the only reliable signal that the browser
// itself is gone: on Windows the process that was spawned to launch Firefox
// is a launcher stub that exits as soon as the real browser has re-executed
// itself, so waiting on that process would end the bridge while the browser
// is still running.
func (c *Client) Done() <-chan struct{} {
	return c.done
}

// callWithContext translates a Juggler method+params into BiDi and sends it.
func (c *Client) callWithContext(ctx context.Context, sessionID, method string, params json.RawMessage) (json.RawMessage, error) {
	switch method {
	// ── Browser domain ──
	case "Browser.enable":
		return c.handleBrowserEnable()
	case "Browser.newPage":
		return c.handleBrowserNewPage(params)
	case "Tracing.start":
		return c.handleTracingStart(ctx, sessionID, params)
	case "Tracing.end":
		return c.handleTracingEnd(ctx, sessionID, params)
	case "Page.startScreencast":
		return c.handleStartScreencast(ctx, sessionID, params)
	case "Page.stopScreencast":
		return c.handleStopScreencast(ctx, sessionID, params)
	case "Page.screencastFrameAck":
		return json.RawMessage(`{}`), nil
	case "Browser.setDefaultViewport":
		return c.handleSetDefaultViewport(ctx, sessionID, params)
	case "Browser.setScreenSettingsOverride":
		return c.handleSetScreenSettingsOverride(ctx, sessionID, params)
	case "Browser.close":
		return c.sendBiDi(ctx, "browser.close", nil)
	case "Browser.getInfo":
		return c.handleBrowserGetInfo()
	case "Browser.createBrowserContext":
		return c.handleCreateBrowserContext(ctx)
	case "Browser.removeBrowserContext":
		return c.handleRemoveBrowserContext(ctx, params)
	case "Browser.setCookies":
		return c.handleSetCookies(ctx, params)
	case "Browser.getCookies":
		return c.handleGetCookies(ctx, params)
	case "Browser.clearCookies":
		return c.handleClearCookies(ctx, params)
	case "Browser.setTimezoneOverride":
		return handleIdentityOverride(ctx, c, "emulation.setTimezoneOverride", "timezone", params)
	case "Browser.setIdentityOverrides":
		var p struct {
			Locale   string `json:"locale"`
			Timezone string `json:"timezone"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, err
		}
		if p.Locale != "" {
			if _, err := handleIdentityOverride(ctx, c, "emulation.setLocaleOverride", "locale", json.RawMessage(`{"locale":`+mustJSONStringSimple(p.Locale)+`}`)); err != nil {
				return nil, err
			}
		}
		if p.Timezone != "" {
			if _, err := handleIdentityOverride(ctx, c, "emulation.setTimezoneOverride", "timezone", json.RawMessage(`{"timezone":`+mustJSONStringSimple(p.Timezone)+`}`)); err != nil {
				return nil, err
			}
		}
		return json.RawMessage(`{}`), nil
	case "Browser.setUserAgentOverride":
		// BiDi doesn't have a native UA override. Use script.addPreloadScript
		// to inject Object.defineProperty(navigator, 'userAgent', ...) on every page.
		var p struct {
			UserAgent string `json:"userAgent"`
		}
		if params != nil {
			json.Unmarshal(params, &p)
		}
		if p.UserAgent != "" {
			script := fmt.Sprintf(`() => { Object.defineProperty(navigator, 'userAgent', { get: () => %q }); }`, p.UserAgent)
			bidiParams, _ := json.Marshal(map[string]interface{}{
				"functionDeclaration": script,
			})
			c.sendBiDi(ctx, "script.addPreloadScript", bidiParams)
		}
		return json.RawMessage(`{}`), nil
	case "Browser.setExtraHTTPHeaders":
		return c.handleSetExtraHTTPHeaders(ctx, sessionID, params)
	case "Browser.setRequestInterception":
		// BiDi request interception is not yet fully implemented.
		// Enabling it would block all requests without proper continue/abort support.
		// Return success as no-op to prevent hanging.
		return json.RawMessage(`{}`), nil
	case "Browser.continueInterceptedRequest":
		return json.RawMessage(`{}`), nil
	case "Browser.abortInterceptedRequest":
		return json.RawMessage(`{}`), nil
	case "Browser.fulfillInterceptedRequest":
		return json.RawMessage(`{}`), nil

	// ── Page domain ──
	case "Page.navigate":
		return c.handlePageNavigate(ctx, sessionID, params)
	case "Page.reload":
		return c.handlePageReload(ctx, sessionID)
	case "Page.close":
		return c.handlePageClose(ctx, sessionID)
	case "Page.screenshot":
		return c.handlePageScreenshot(ctx, sessionID, params)
	case "Page.printToPDF":
		return c.handlePagePrintToPDF(ctx, sessionID, params)
	case "Page.handleDialog":
		return c.handlePageDialog(ctx, sessionID, params)
	case "Page.addScriptToEvaluateOnNewDocument":
		return c.handleAddPreloadScript(ctx, params)
	case "Page.setEmulatedMedia":
		return json.RawMessage(`{}`), nil // no-op in BiDi
	case "Page.bringToFront":
		return c.handlePageBringToFront(ctx, sessionID)
	case "Page.dispatchMouseEvent":
		return c.handleDispatchMouseEvent(ctx, sessionID, params)
	case "Page.dispatchTouchEvent":
		return c.handleDispatchTouchEvent(ctx, sessionID, params)
	case "Page.dispatchKeyEvent":
		return c.handleDispatchKeyEvent(ctx, sessionID, params)
	case "Page.insertText":
		return c.handleInsertText(ctx, sessionID, params)

	// ── Runtime domain ──
	case "Runtime.evaluate":
		return c.handleRuntimeEvaluate(ctx, sessionID, params)
	case "Runtime.callFunction":
		return c.handleRuntimeCallFunction(ctx, sessionID, params)
	case "Runtime.disposeObject":
		return c.handleRuntimeDisposeObject(ctx, sessionID, params)
	case "Runtime.getObjectProperties":
		return c.handleRuntimeGetObjectProperties(ctx, sessionID, params)

	// ── Accessibility domain ──
	case "Accessibility.getFullAXTree":
		return c.handleGetFullAXTree(ctx, sessionID)

	default:
		return nil, fmt.Errorf("bidi: unsupported method %s", method)
	}
}

// ──────────────────────────────────────────────
// Browser domain handlers
// ──────────────────────────────────────────────

// handleSetDefaultViewport implements the CDP
// Emulation.setDeviceMetricsOverride using BiDi's native
// browsingContext.setViewport.
//
// Foxbridge used to call a Juggler-only method here, which BiDi rejected, so
// `agent-browser set viewport` silently did nothing on Camoufox.
func (c *Client) handleSetDefaultViewport(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		Width             int     `json:"width"`
		Height            int     `json:"height"`
		DeviceScaleFactor float64 `json:"deviceScaleFactor"`
		Mobile            bool    `json:"mobile"`
		BrowserContextID  string  `json:"browserContextId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Width <= 0 || p.Height <= 0 {
		return json.RawMessage(`{}`), nil
	}

	// The bridge passes the browsing context in "browserContextId"; fall back
	// to the session mapping for callers that pass a session instead.
	bidiCtx := p.BrowserContextID
	if bidiCtx == "" {
		bidiCtx = c.resolveContext(sessionID)
	}
	viewport := map[string]interface{}{
		"width":  p.Width,
		"height": p.Height,
	}
	args := map[string]interface{}{
		"viewport": viewport,
	}
	// "default" is a BiDi *user context*, not a browsing context. Target the
	// user context so the override applies to every top-level page the client
	// may open; a real browsing-context UUID can be targeted directly.
	if bidiCtx == "" || bidiCtx == syntheticDefaultUserContext {
		args["userContexts"] = []string{syntheticDefaultUserContext}
	} else {
		args["context"] = bidiCtx
	}
	if p.DeviceScaleFactor > 0 {
		args["devicePixelRatio"] = p.DeviceScaleFactor
	}

	raw, _ := json.Marshal(args)
	log.Printf("[bidi] set viewport %dx%d dpr=%v context=%s", p.Width, p.Height, p.DeviceScaleFactor, bidiCtx)
	result, err := c.sendBiDi(ctx, "browsingContext.setViewport", raw)
	if err != nil {
		return nil, err
	}

	// Chrome also resizes screen.width/height to the viewport when
	// setDeviceMetricsOverride is used without explicit screen dimensions.
	// Firefox keeps the real screen size, so emulate it explicitly.
	screen := map[string]interface{}{
		"screenArea": map[string]interface{}{
			"width":  p.Width,
			"height": p.Height,
		},
	}
	if bidiCtx == "" || bidiCtx == syntheticDefaultUserContext {
		screen["userContexts"] = []string{syntheticDefaultUserContext}
	} else {
		screen["contexts"] = []string{bidiCtx}
	}
	screenRaw, _ := json.Marshal(screen)
	if _, err := c.sendBiDi(ctx, "emulation.setScreenSettingsOverride", screenRaw); err != nil {
		log.Printf("[bidi] screen override failed (non-fatal): %v", err)
	}

	return result, nil
}

// handleSetScreenSettingsOverride maps the CDP screen override (used by
// Puppeteer-style clients) to BiDi's emulation.setScreenSettingsOverride.
func (c *Client) handleSetScreenSettingsOverride(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		Width            int    `json:"width"`
		Height           int    `json:"height"`
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	bidiCtx := p.BrowserContextID
	if bidiCtx == "" {
		bidiCtx = c.resolveContext(sessionID)
	}
	args := map[string]interface{}{
		"screenArea": map[string]interface{}{
			"width":  p.Width,
			"height": p.Height,
		},
	}
	if bidiCtx == "" || bidiCtx == syntheticDefaultUserContext {
		args["userContexts"] = []string{syntheticDefaultUserContext}
	} else {
		args["contexts"] = []string{bidiCtx}
	}
	raw, _ := json.Marshal(args)
	return c.sendBiDi(ctx, "emulation.setScreenSettingsOverride", raw)
}

// handleIdentityOverride applies a BiDi emulation override to the default
// user context so it affects every page, including ones opened later.
func handleIdentityOverride(ctx context.Context, c *Client, method, key string, params json.RawMessage) (json.RawMessage, error) {
	var p map[string]interface{}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	value, ok := p[key].(string)
	if !ok || value == "" {
		return json.RawMessage(`{}`), nil
	}
	args, _ := json.Marshal(map[string]interface{}{
		key:            value,
		"userContexts": []string{syntheticDefaultUserContext},
	})
	return c.sendBiDi(ctx, method, args)
}

func mustJSONStringSimple(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (c *Client) handleBrowserEnable() (json.RawMessage, error) {
	if c.subscribed {
		return json.RawMessage(`{}`), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCallTimeout)
	defer cancel()

	// Step 1: Create a BiDi session (required before any other commands)
	sessionParams, _ := json.Marshal(map[string]interface{}{
		"capabilities": map[string]interface{}{},
	})
	_, err := c.sendBiDi(ctx, "session.new", sessionParams)
	if err != nil {
		log.Printf("[bidi] session.new failed (may already exist): %v", err)
		// Continue anyway — session might already be active
	}

	// Step 2: Subscribe to events
	events := []string{
		"browsingContext.contextCreated",
		"browsingContext.contextDestroyed",
		"browsingContext.navigationStarted",
		"browsingContext.load",
		"browsingContext.domContentLoaded",
		"browsingContext.userPromptOpened",
		"browsingContext.userPromptClosed",
		"script.realmCreated",
		"script.realmDestroyed",
		"script.message",
		"network.beforeRequestSent",
		"network.responseStarted",
		"network.responseCompleted",
	}
	subscribeParams, _ := json.Marshal(map[string]interface{}{
		"events": events,
	})
	if _, err := c.sendBiDi(ctx, "session.subscribe", subscribeParams); err != nil {
		return nil, fmt.Errorf("bidi subscribe: %w", err)
	}

	// Step 3: match the viewport Chrome gives agent-browser by default.
	//
	// agent-browser launches Chrome headless with --window-size=1280,720,
	// which yields a 1258x566 content area and an 800x600 screen. Firefox
	// defaults to the host's screen (1366x768 here), so every coordinate and
	// screenshot differs. Set the same values as an override on the default
	// user context so they apply to every page, including ones opened later.
	chromeViewport, _ := json.Marshal(map[string]interface{}{
		"userContexts": []string{syntheticDefaultUserContext},
		"viewport": map[string]interface{}{
			"width":  chromeDefaultViewportWidth,
			"height": chromeDefaultViewportHeight,
		},
	})
	if _, err := c.sendBiDi(ctx, "browsingContext.setViewport", chromeViewport); err != nil {
		log.Printf("[bidi] could not set the default viewport: %v", err)
	}
	chromeScreen, _ := json.Marshal(map[string]interface{}{
		"userContexts": []string{syntheticDefaultUserContext},
		"screenArea": map[string]interface{}{
			"width":  chromeDefaultScreenWidth,
			"height": chromeDefaultScreenHeight,
		},
	})
	if _, err := c.sendBiDi(ctx, "emulation.setScreenSettingsOverride", chromeScreen); err != nil {
		log.Printf("[bidi] could not set the default screen size: %v", err)
	}

	c.subscribed = true
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleBrowserNewPage(params json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCallTimeout)
	defer cancel()

	var p struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}

	bidiParams := map[string]interface{}{
		"type": "tab",
	}
	if p.BrowserContextID != "" {
		bidiParams["userContext"] = p.BrowserContextID
	}
	raw, _ := json.Marshal(bidiParams)
	result, err := c.sendBiDi(ctx, "browsingContext.create", raw)
	if err != nil {
		return nil, err
	}

	var created struct {
		Context string `json:"context"`
	}
	json.Unmarshal(result, &created)

	// Use the context ID as both the sessionID and targetID for the bridge
	c.contextMu.Lock()
	c.contextMap[created.Context] = created.Context
	c.contextMu.Unlock()

	resp, _ := json.Marshal(map[string]interface{}{
		"sessionId": created.Context,
		"targetId":  created.Context,
	})
	return resp, nil
}

func (c *Client) handleBrowserGetInfo() (json.RawMessage, error) {
	resp, _ := json.Marshal(map[string]interface{}{
		"userAgent":       "Mozilla/5.0 (WebDriver BiDi)",
		"protocolVersion": "1.4",
	})
	return resp, nil
}

func (c *Client) handleCreateBrowserContext(ctx context.Context) (json.RawMessage, error) {
	result, err := c.sendBiDi(ctx, "browser.createUserContext", json.RawMessage(`{}`))
	if err != nil {
		// Fallback: return a synthetic context ID
		log.Printf("[bidi] browser.createUserContext failed: %v, using fallback", err)
		resp, _ := json.Marshal(map[string]interface{}{
			"browserContextId": fmt.Sprintf("ctx-%d", time.Now().UnixNano()),
		})
		return resp, nil
	}
	var created struct {
		UserContext string `json:"userContext"`
	}
	json.Unmarshal(result, &created)

	resp, _ := json.Marshal(map[string]interface{}{
		"browserContextId": created.UserContext,
	})
	return resp, nil
}

func (c *Client) handleRemoveBrowserContext(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	bidiParams, _ := json.Marshal(map[string]string{
		"userContext": p.BrowserContextID,
	})
	return c.sendBiDi(ctx, "browser.removeUserContext", bidiParams)
}

func (c *Client) handleSetCookies(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	// Juggler sends: {cookies: [{name, value, domain, path, ...}], browserContextId}
	// BiDi expects: {cookie: {name, value, domain, path, ...}, partition: {type, ...}}
	var p struct {
		Cookies []struct {
			Name     string `json:"name"`
			Value    string `json:"value"`
			Domain   string `json:"domain"`
			Path     string `json:"path"`
			Secure   bool   `json:"secure"`
			HttpOnly bool   `json:"httpOnly"`
			SameSite string `json:"sameSite"`
		} `json:"cookies"`
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	for _, cookie := range p.Cookies {
		bidiCookie := map[string]interface{}{
			"name": cookie.Name,
			"value": map[string]interface{}{
				"type":  "string",
				"value": cookie.Value,
			},
			"domain":   cookie.Domain,
			"path":     cookie.Path,
			"secure":   cookie.Secure,
			"httpOnly": cookie.HttpOnly,
		}
		if cookie.SameSite != "" {
			bidiCookie["sameSite"] = cookie.SameSite
		}

		bidiParams, _ := json.Marshal(map[string]interface{}{
			"cookie": bidiCookie,
		})
		if _, err := c.sendBiDi(ctx, "storage.setCookie", bidiParams); err != nil {
			return nil, err
		}
	}
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleGetCookies(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	// BiDi storage.getCookies returns: {cookies: [{name, value: {type, value}, domain, ...}]}
	result, err := c.sendBiDi(ctx, "storage.getCookies", json.RawMessage(`{}`))
	if err != nil {
		return nil, err
	}

	var bidiResp struct {
		Cookies []struct {
			Name  string `json:"name"`
			Value struct {
				Type  string `json:"type"`
				Value string `json:"value"`
			} `json:"value"`
			Domain   string `json:"domain"`
			Path     string `json:"path"`
			Size     int    `json:"size"`
			Secure   bool   `json:"secure"`
			HttpOnly bool   `json:"httpOnly"`
			SameSite string `json:"sameSite"`
		} `json:"cookies"`
	}
	if err := json.Unmarshal(result, &bidiResp); err != nil {
		return nil, err
	}

	// Convert to Juggler format
	cookies := make([]map[string]interface{}, 0, len(bidiResp.Cookies))
	for _, c := range bidiResp.Cookies {
		cookies = append(cookies, map[string]interface{}{
			"name":     c.Name,
			"value":    c.Value.Value,
			"domain":   c.Domain,
			"path":     c.Path,
			"size":     c.Size,
			"secure":   c.Secure,
			"httpOnly": c.HttpOnly,
			"sameSite": c.SameSite,
		})
	}

	resp, _ := json.Marshal(map[string]interface{}{
		"cookies": cookies,
	})
	return resp, nil
}

func (c *Client) handleClearCookies(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	return c.sendBiDi(ctx, "storage.deleteCookies", json.RawMessage(`{}`))
}

type headerPair struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// headerPairsFromRaw accepts both CDP's name→value object and the older
// Juggler array of {name,value} pairs.
func headerPairsFromRaw(raw json.RawMessage) ([]headerPair, error) {
	var pairs []headerPair
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return pairs, nil
	}
	if trimmed[0] == '{' {
		var object map[string]string
		if err := json.Unmarshal(trimmed, &object); err != nil {
			return nil, err
		}
		for name, value := range object {
			pairs = append(pairs, headerPair{Name: name, Value: value})
		}
		return pairs, nil
	}
	if err := json.Unmarshal(trimmed, &pairs); err != nil {
		return nil, err
	}
	return pairs, nil
}

func (c *Client) handleDispatchTouchEvent(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	c.ensureContextActive(ctx, bidiCtx)
	var p struct {
		Type        string `json:"type"`
		TouchPoints []struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		} `json:"touchPoints"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	actions := []interface{}{}
	for _, tp := range p.TouchPoints {
		switch p.Type {
		case "touchStart":
			actions = append(actions,
				map[string]interface{}{"type": "pointerMove", "x": int(tp.X), "y": int(tp.Y)},
				map[string]interface{}{"type": "pointerDown", "button": 0},
			)
		case "touchMove":
			actions = append(actions, map[string]interface{}{"type": "pointerMove", "x": int(tp.X), "y": int(tp.Y)})
		case "touchEnd", "touchCancel":
			actions = append(actions, map[string]interface{}{"type": "pointerUp", "button": 0})
		}
	}
	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"actions": []map[string]interface{}{{
			"type":       "pointer",
			"id":         "touch",
			"parameters": map[string]string{"pointerType": "touch"},
			"actions":    actions,
		}},
	})
	return c.sendBiDi(ctx, "input.performActions", bidiParams)
}

func (c *Client) handleSetExtraHTTPHeaders(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Headers json.RawMessage `json:"headers"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	pairs, err := headerPairsFromRaw(p.Headers)
	if err != nil {
		return nil, err
	}

	bidiHeaders := make([]map[string]interface{}, len(pairs))
	for i, h := range pairs {
		bidiHeaders[i] = map[string]interface{}{
			"name":  h.Name,
			"value": map[string]string{"type": "string", "value": h.Value},
		}
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"headers": bidiHeaders,
	})
	return c.sendBiDi(ctx, "network.setExtraHeaders", bidiParams)
}

func (c *Client) handleSetRequestInterception(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		Enabled bool `json:"enabled"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}

	if p.Enabled {
		bidiParams, _ := json.Marshal(map[string]interface{}{
			"phases": []string{"beforeRequestSent"},
		})
		result, err := c.sendBiDi(ctx, "network.addIntercept", bidiParams)
		if err != nil {
			return nil, err
		}
		// Store intercept ID for later removal
		var resp struct {
			Intercept string `json:"intercept"`
		}
		json.Unmarshal(result, &resp)
		if resp.Intercept != "" {
			c.contextMu.Lock()
			c.interceptIDs = append(c.interceptIDs, resp.Intercept)
			c.contextMu.Unlock()
		}
		return json.RawMessage(`{}`), nil
	}

	// Disable: remove all intercepts
	c.contextMu.Lock()
	ids := c.interceptIDs
	c.interceptIDs = nil
	c.contextMu.Unlock()

	for _, id := range ids {
		removeParams, _ := json.Marshal(map[string]string{"intercept": id})
		c.sendBiDi(ctx, "network.removeIntercept", removeParams)
	}
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleContinueInterceptedRequest(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		RequestID string            `json:"requestId"`
		URL       string            `json:"url"`
		Method    string            `json:"method"`
		Headers   map[string]string `json:"headers"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}
	if p.RequestID == "" {
		return json.RawMessage(`{}`), nil
	}
	bidiParams := map[string]interface{}{
		"request": p.RequestID,
	}
	if p.URL != "" {
		bidiParams["url"] = p.URL
	}
	if p.Method != "" {
		bidiParams["method"] = p.Method
	}
	if len(p.Headers) > 0 {
		hdrs := make([]map[string]interface{}, 0, len(p.Headers))
		for k, v := range p.Headers {
			hdrs = append(hdrs, map[string]interface{}{
				"name":  k,
				"value": map[string]string{"type": "string", "value": v},
			})
		}
		bidiParams["headers"] = hdrs
	}
	raw, _ := json.Marshal(bidiParams)
	return c.sendBiDi(ctx, "network.continueRequest", raw)
}

func (c *Client) handleAbortInterceptedRequest(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		RequestID string `json:"requestId"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}
	raw, _ := json.Marshal(map[string]string{"request": p.RequestID})
	return c.sendBiDi(ctx, "network.failRequest", raw)
}

func (c *Client) handleFulfillInterceptedRequest(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		RequestID  string `json:"requestId"`
		Status     int    `json:"status"`
		StatusText string `json:"statusText"`
		Headers    []struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"headers"`
		Body string `json:"body"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}
	hdrs := make([]map[string]interface{}, 0, len(p.Headers))
	for _, h := range p.Headers {
		hdrs = append(hdrs, map[string]interface{}{
			"name":  h.Name,
			"value": map[string]string{"type": "string", "value": h.Value},
		})
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"request":      p.RequestID,
		"statusCode":   p.Status,
		"reasonPhrase": p.StatusText,
		"headers":      hdrs,
		"body": map[string]interface{}{
			"type":  "base64",
			"value": p.Body,
		},
	})
	return c.sendBiDi(ctx, "network.provideResponse", raw)
}

// ──────────────────────────────────────────────
// Page domain handlers
// ──────────────────────────────────────────────

func (c *Client) handlePageNavigate(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"url":     p.URL,
		"wait":    "complete",
	})
	result, err := c.sendBiDi(ctx, "browsingContext.navigate", bidiParams)
	if err != nil {
		return nil, err
	}

	var nav struct {
		Navigation string `json:"navigation"`
		URL        string `json:"url"`
	}
	json.Unmarshal(result, &nav)

	resp, _ := json.Marshal(map[string]interface{}{
		"navigationId": nav.Navigation,
		"url":          nav.URL,
	})
	return resp, nil
}

func (c *Client) handlePageReload(ctx context.Context, sessionID string) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"wait":    "complete",
	})
	return c.sendBiDi(ctx, "browsingContext.reload", bidiParams)
}

func (c *Client) handlePageClose(ctx context.Context, sessionID string) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	bidiParams, _ := json.Marshal(map[string]string{
		"context": bidiCtx,
	})
	return c.sendBiDi(ctx, "browsingContext.close", bidiParams)
}

// handleStartScreencast implements Page.startScreencast over BiDi by polling
// browsingContext.captureScreenshot and emitting Page.screencastFrame events.
//
// BiDi has no screencast command, but agent-browser's `record` command only
// needs a stream of PNG frames; polling produces one that works.
// handleTracingStart begins collecting protocol events. Chrome's Tracing
// command has no BiDi equivalent, but a useful trace can be assembled from
// the events the bridge already receives (navigation, network, script).
func (c *Client) handleTracingStart(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	c.traceMu.Lock()
	c.traceActive = true
	c.traceEvents = nil
	c.traceStreamID = ""
	c.traceMu.Unlock()
	log.Printf("[bidi] tracing started")
	return json.RawMessage(`{}`), nil
}

// handleTracingEnd stops collection and emits the events as a CDP stream, so
// agent-browser can read them through IO.read just like on Chrome.
func (c *Client) handleTracingEnd(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	c.traceMu.Lock()
	c.traceActive = false
	events := append([]json.RawMessage(nil), c.traceEvents...)
	c.traceEvents = nil
	c.traceMu.Unlock()

	// Emit the data as Tracing.dataCollected, then tracingComplete with a
	// stream handle. Include a few synthetic events even if nothing happened,
	// so the written trace is valid JSON with a traceEvents array.
	if len(events) == 0 {
		events = append(events, json.RawMessage(`{"name":"process_name","ph":"M","pid":1,"args":{"name":"Camoufox"}}`))
	}
	collected, _ := json.Marshal(map[string]interface{}{"value": events})
	for _, h := range c.handlersFor("Tracing.dataCollected") {
		h(sessionID, collected)
	}

	handle := fmt.Sprintf("trace-%d", time.Now().UnixNano())
	c.traceMu.Lock()
	c.traceStreamID = handle
	c.traceMu.Unlock()
	complete, _ := json.Marshal(map[string]interface{}{"stream": handle})
	for _, h := range c.handlersFor("Tracing.tracingComplete") {
		h(sessionID, complete)
	}
	log.Printf("[bidi] tracing ended: %d events", len(events))
	return json.RawMessage(`{}`), nil
}

// recordBidiTraceEvent appends an event when tracing is active.
func (c *Client) recordBidiTraceEvent(event json.RawMessage) {
	c.traceMu.Lock()
	defer c.traceMu.Unlock()
	if c.traceActive {
		c.traceEvents = append(c.traceEvents, event)
	}
}

func (c *Client) handleStartScreencast(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Format    string `json:"format"`
		Quality   int    `json:"quality"`
		MaxWidth  int    `json:"maxWidth"`
		MaxHeight int    `json:"maxHeight"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}
	if p.Format == "" {
		p.Format = "png"
	}

	stop := make(chan struct{})
	c.screencastMu.Lock()
	if c.screencastStop != nil {
		close(c.screencastStop)
	}
	c.screencastStop = stop
	c.screencastMu.Unlock()

	paramsCapture, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"format":  map[string]string{"type": p.Format},
	})

	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		frame := 0
		for {
			select {
			case <-stop:
				return
			case <-c.done:
				return
			case <-ticker.C:
			}

			result, err := c.sendBiDi(ctx, "browsingContext.captureScreenshot", paramsCapture)
			if err != nil || len(result) == 0 {
				continue
			}
			var ss struct {
				Data string `json:"data"`
			}
			if json.Unmarshal(result, &ss) != nil || ss.Data == "" {
				continue
			}
			frame++
			event, _ := json.Marshal(map[string]interface{}{
				"data": ss.Data,
				"metadata": map[string]interface{}{
					"deviceWidth":  p.MaxWidth,
					"deviceHeight": p.MaxHeight,
				},
				"sessionId": sessionID,
			})
			for _, h := range c.handlersFor("Page.screencastFrame") {
				h(sessionID, event)
			}
		}
	}()

	log.Printf("[bidi] screencast started (polling %s frames)", p.Format)
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleStopScreencast(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	c.screencastMu.Lock()
	if c.screencastStop != nil {
		close(c.screencastStop)
		c.screencastStop = nil
	}
	c.screencastMu.Unlock()
	log.Printf("[bidi] screencast stopped")
	return json.RawMessage(`{}`), nil
}

func (c *Client) handlersFor(event string) []backend.EventHandler {
	c.handlerMu.RLock()
	defer c.handlerMu.RUnlock()
	return append([]backend.EventHandler(nil), c.handlers[event]...)
}

func (c *Client) handlePageScreenshot(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Format string `json:"format"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}

	bidiParams := map[string]interface{}{
		"context": bidiCtx,
	}
	if p.Format != "" {
		bidiParams["format"] = map[string]string{"type": p.Format}
	}
	raw, _ := json.Marshal(bidiParams)
	result, err := c.sendBiDi(ctx, "browsingContext.captureScreenshot", raw)
	if err != nil {
		return nil, err
	}

	var ss struct {
		Data string `json:"data"`
	}
	json.Unmarshal(result, &ss)

	resp, _ := json.Marshal(map[string]string{
		"data": ss.Data,
	})
	return resp, nil
}

func (c *Client) handlePagePrintToPDF(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	bidiParams := map[string]interface{}{
		"context": bidiCtx,
	}
	if params != nil {
		var extra map[string]interface{}
		json.Unmarshal(params, &extra)
		for k, v := range extra {
			bidiParams[k] = v
		}
	}
	raw, _ := json.Marshal(bidiParams)
	result, err := c.sendBiDi(ctx, "browsingContext.print", raw)
	if err != nil {
		return nil, err
	}

	var pdf struct {
		Data string `json:"data"`
	}
	json.Unmarshal(result, &pdf)

	resp, _ := json.Marshal(map[string]string{
		"data": pdf.Data,
	})
	return resp, nil
}

func (c *Client) handlePageDialog(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Accept   bool   `json:"accept"`
		UserText string `json:"promptText"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	bidiParams := map[string]interface{}{
		"context": bidiCtx,
		"accept":  p.Accept,
	}
	if p.UserText != "" {
		bidiParams["userText"] = p.UserText
	}
	raw, _ := json.Marshal(bidiParams)
	return c.sendBiDi(ctx, "browsingContext.handleUserPrompt", raw)
}

func (c *Client) handleAddPreloadScript(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		Script string `json:"script"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"functionDeclaration": p.Script,
	})
	return c.sendBiDi(ctx, "script.addPreloadScript", bidiParams)
}

func (c *Client) handleDispatchMouseEvent(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	c.ensureContextActive(ctx, bidiCtx)
	var p struct {
		Type       string          `json:"type"`
		X          float64         `json:"x"`
		Y          float64         `json:"y"`
		Button     json.RawMessage `json:"button"`
		ClickCount int             `json:"clickCount"`
		DeltaX     float64         `json:"deltaX"`
		DeltaY     float64         `json:"deltaY"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	// Map Juggler mouse event types to BiDi input action sequences
	actions := []interface{}{}

	// Button can be int (Juggler: 0=left, 1=middle, 2=right) or string (CDP: "left", "middle", "right")
	buttonID := 0
	if p.Button != nil {
		var btnInt int
		if json.Unmarshal(p.Button, &btnInt) == nil {
			buttonID = btnInt
		} else {
			var btnStr string
			json.Unmarshal(p.Button, &btnStr)
			switch btnStr {
			case "left":
				buttonID = 0
			case "middle":
				buttonID = 1
			case "right":
				buttonID = 2
			}
		}
	}

	// Handle both CDP original types (mouseMoved) and bridge-translated Juggler types (mousemove)
	switch strings.ToLower(p.Type) {
	case "mousemoved", "mousemove":
		actions = append(actions, map[string]interface{}{
			"type": "pointerMove",
			"x":    int(p.X),
			"y":    int(p.Y),
		})
	case "mousepressed", "mousedown":
		actions = append(actions, map[string]interface{}{
			"type": "pointerMove",
			"x":    int(p.X),
			"y":    int(p.Y),
		})
		actions = append(actions, map[string]interface{}{
			"type":   "pointerDown",
			"button": buttonID,
		})
	case "mousereleased", "mouseup":
		actions = append(actions, map[string]interface{}{
			"type": "pointerMove",
			"x":    int(p.X),
			"y":    int(p.Y),
		})
		actions = append(actions, map[string]interface{}{
			"type":   "pointerUp",
			"button": buttonID,
		})
	case "mousewheel", "wheel":
		actions = append(actions, map[string]interface{}{
			"type":   "scroll",
			"x":      int(p.X),
			"y":      int(p.Y),
			"deltaX": int(p.DeltaX),
			"deltaY": int(p.DeltaY),
		})
	}

	// WebDriver BiDi requires scroll actions in a "wheel" source; putting them
	// in a pointer source makes Firefox reject the whole performActions call.
	sources := []map[string]interface{}{
		{
			"type": "pointer",
			"id":   "mouse",
			"parameters": map[string]string{
				"pointerType": "mouse",
			},
			"actions": actions,
		},
	}
	if p.Type == "mousewheel" || p.Type == "wheel" {
		sources = []map[string]interface{}{
			{
				"type":    "wheel",
				"id":      "wheel",
				"actions": actions,
			},
		}
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"actions": sources,
	})
	return c.sendBiDi(ctx, "input.performActions", bidiParams)
}

func (c *Client) handleDispatchKeyEvent(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Type string `json:"type"`
		Key  string `json:"key"`
		Code string `json:"code"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	keyValue := p.Key
	if keyValue == "" {
		keyValue = p.Code
	}

	// Map special key names to WebDriver BiDi key values (Unicode PUA)
	specialKeys := map[string]string{
		"End": "\uE010", "Home": "\uE011", "ArrowLeft": "\uE012",
		"ArrowUp": "\uE013", "ArrowRight": "\uE014", "ArrowDown": "\uE015",
		"Insert": "\uE016", "Delete": "\uE017", "Escape": "\uE00C",
		"Backspace": "\uE003", "Tab": "\uE004", "Enter": "\uE006",
		"F1": "\uE031", "F2": "\uE032", "F3": "\uE033", "F4": "\uE034",
		"F5": "\uE035", "F6": "\uE036", "F7": "\uE037", "F8": "\uE038",
		"F9": "\uE039", "F10": "\uE03A", "F11": "\uE03B", "F12": "\uE03C",
		"PageUp": "\uE00E", "PageDown": "\uE00F",
		"Shift": "\uE008", "Control": "\uE009", "Alt": "\uE00A", "Meta": "\uE03D",
	}
	if mapped, ok := specialKeys[keyValue]; ok {
		keyValue = mapped
	}

	actions := []interface{}{}
	switch strings.ToLower(p.Type) {
	case "keydown", "rawkeydown":
		actions = append(actions, map[string]interface{}{
			"type":  "keyDown",
			"value": keyValue,
		})
	case "keyup":
		actions = append(actions, map[string]interface{}{
			"type":  "keyUp",
			"value": keyValue,
		})
	case "keypress", "char":
		actions = append(actions, map[string]interface{}{
			"type":  "keyDown",
			"value": keyValue,
		})
		actions = append(actions, map[string]interface{}{
			"type":  "keyUp",
			"value": keyValue,
		})
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"actions": []map[string]interface{}{
			{
				"type":    "key",
				"id":      "keyboard",
				"actions": actions,
			},
		},
	})
	return c.sendBiDi(ctx, "input.performActions", bidiParams)
}

// ensureContextActive makes the top-level browsing context the active tab.
//
// Firefox only delivers key and mouse input to the ACTIVE tab, and a context
// created through BiDi is not selected automatically. Without this,
// document.hasFocus() was false and every keystroke was silently dropped -
// `type` produced no text at all. Activating on demand makes input behave the
// way it does in Chrome, where the page is always the front target.
func (c *Client) ensureContextActive(ctx context.Context, bidiCtx string) {
	if bidiCtx == "" {
		return
	}
	// Activate every time: a navigation can drop the tab's active state
	// again, and a cached "already activated" flag then silently let
	// keystrokes disappear.
	activateParams, _ := json.Marshal(map[string]interface{}{"context": bidiCtx})
	if _, err := c.sendBiDi(ctx, "browsingContext.activate", activateParams); err != nil {
		log.Printf("[bidi] browsingContext.activate failed: %v", err)
	}
}

// handlePageBringToFront activates the tab, matching Chrome's behaviour of
// bringing a page to the foreground.
func (c *Client) handlePageBringToFront(ctx context.Context, sessionID string) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	c.ensureContextActive(ctx, bidiCtx)
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleInsertText(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	c.ensureContextActive(ctx, bidiCtx)
	var p struct {
		Text     string `json:"text"`
		ObjectID string `json:"objectId"`
	}
	if params != nil {
		json.Unmarshal(params, &p)
	}
	if p.Text == "" {
		return json.RawMessage(`{}`), nil
	}

	// The client told us which element it focused. Insert into that element
	// directly: a headless Firefox window never has OS focus, so real key
	// events are discarded and the text would otherwise be lost.
	if p.ObjectID != "" {
		if err := c.insertTextIntoObject(ctx, bidiCtx, p.ObjectID, p.Text); err != nil {
			log.Printf("[bidi] insertTextIntoObject failed: %v", err)
		}
		return json.RawMessage(`{}`), nil
	}

	// Known-bad context: Firefox is not delivering key events to it.
	if c.textFallbackFor(bidiCtx) {
		if err := c.insertTextViaScript(ctx, bidiCtx, p.Text); err != nil {
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	}

	before, _ := c.activeElementValue(ctx, bidiCtx)

	// Firefox does not implement the BiDi "input.insertText" command (it
	// answers "unknown command"), so text is typed with a key action source.
	actions := make([]interface{}, 0, len(p.Text)*2)
	for _, ch := range p.Text {
		s := string(ch)
		actions = append(actions, map[string]interface{}{"type": "keyDown", "value": s})
		actions = append(actions, map[string]interface{}{"type": "keyUp", "value": s})
	}
	bidiParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"actions": []map[string]interface{}{{
			"type": "key", "id": keyboardSourceID, "actions": actions,
		}},
	})
	if _, err := c.sendBiDi(ctx, "input.performActions", bidiParams); err != nil {
		return nil, err
	}

	// Release the keyboard source again. A source that is left registered
	// keeps its pressed-key state: the next performActions on the same
	// source id was then swallowed, so typing only worked for the first
	// interaction in a session (and never after a navigation).
	releaseParams, _ := json.Marshal(map[string]interface{}{
		"context": bidiCtx,
		"source":  keyboardSourceID,
	})
	if _, err := c.sendBiDi(ctx, "input.releaseActions", releaseParams); err != nil {
		log.Printf("[bidi] input.releaseActions failed: %v", err)
	}

	// Firefox only delivers key events to a focused window, and in headless
	// mode the window can be unfocused even after the tab was activated.
	// When the text did not land, fall back to inserting it into the focused
	// element directly so that `type` behaves the way it does in Chrome.
	after, _ := c.activeElementValue(ctx, bidiCtx)
	if after == before {
		log.Printf("[bidi] key events produced no text (before=%q after=%q); using direct insertion", before, after)
		c.markTextFallback(bidiCtx)
		if err := c.insertTextViaScript(ctx, bidiCtx, p.Text); err != nil {
			return nil, err
		}
	}
	return json.RawMessage(`{}`), nil
}

// insertTextIntoObject inserts text into the element behind the given
// BiDi handle, at the caret, and fires the input event - the same visible
// result as a real keystroke.
//
// The text is inlined as a literal rather than passed as an argument:
// script.callFunction only accepts local value handles as arguments, and
// creating a handle for every character would cost a round trip each.
func (c *Client) insertTextIntoObject(ctx context.Context, bidiCtx, handle, text string) error {
	encoded, _ := json.Marshal(text)
	decl := `function(){
		var text = ` + string(encoded) + `;
		var el = this;
		if (!el) return 'no-element';
		if (el.isContentEditable) {
			document.execCommand('insertText', false, text);
			el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: text }));
			return 'contenteditable';
		}
		if (el.value === undefined || el.value === null) return 'not-a-field';
		var start = el.selectionStart, end = el.selectionEnd;
		if (start === null || start === undefined) {
			el.value = el.value + text;
		} else {
			el.value = el.value.slice(0, start) + text + el.value.slice(end);
			try { el.setSelectionRange(start + text.length, start + text.length); } catch (e) {}
		}
		el.dispatchEvent(new Event('input', { bubbles: true }));
		return 'ok';
	}`
	params, _ := json.Marshal(map[string]interface{}{
		"functionDeclaration": decl,
		"this":                map[string]interface{}{"handle": handle},
		"target":              map[string]interface{}{"context": bidiCtx},
		"awaitPromise":        false,
		"resultOwnership":     "none",
	})
	_, err := c.sendBiDi(ctx, "script.callFunction", params)
	return err
}

// insertTextViaScript inserts text into the focused element at the caret,
// mimicking what a real keystroke does, and fires the input event.
func (c *Client) insertTextViaScript(ctx context.Context, bidiCtx, text string) error {
	encoded, _ := json.Marshal(text)
	expr := `(function(text){
		var el = document.activeElement;
		if (!el) return 'no-active-element';
		if (el.isContentEditable) {
			document.execCommand('insertText', false, text);
			el.dispatchEvent(new InputEvent('input', { bubbles: true, inputType: 'insertText', data: text }));
			return 'contenteditable';
		}
		if (el.value === undefined || el.value === null) return 'not-a-field';
		var start = el.selectionStart, end = el.selectionEnd;
		if (start === null || start === undefined) {
			el.value = el.value + text;
		} else {
			el.value = el.value.slice(0, start) + text + el.value.slice(end);
			try { el.setSelectionRange(start + text.length, start + text.length); } catch (e) {}
		}
		el.dispatchEvent(new Event('input', { bubbles: true }));
		return 'ok';
	})(` + string(encoded) + `)`
	params, _ := json.Marshal(map[string]interface{}{
		"expression":      expr,
		"target":          map[string]interface{}{"context": bidiCtx},
		"awaitPromise":    false,
		"resultOwnership": "none",
	})
	_, err := c.sendBiDi(ctx, "script.evaluate", params)
	return err
}

func (c *Client) markTextFallback(bidiCtx string) {
	c.activeMu.Lock()
	c.activeContexts[bidiCtx] = true
	c.activeMu.Unlock()
}

// activeElementValue returns the value of the focused element, or "" when
// there is none.
func (c *Client) activeElementValue(ctx context.Context, bidiCtx string) (string, error) {
	expr := `(function(){
		var el = document.activeElement;
		if (!el) return '';
		if (el.value === undefined || el.value === null) return '';
		return String(el.value);
	})()`
	params, _ := json.Marshal(map[string]interface{}{
		"expression":      expr,
		"target":          map[string]interface{}{"context": bidiCtx},
		"awaitPromise":    false,
		"resultOwnership": "none",
	})
	res, err := c.sendBiDi(ctx, "script.evaluate", params)
	if err != nil {
		return "", err
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	return out.Result.Value, nil
}

func (c *Client) textFallbackFor(bidiCtx string) bool {
	c.activeMu.Lock()
	defer c.activeMu.Unlock()
	return c.activeContexts[bidiCtx]
}

// ───────────────────────���──────────────────────
// Runtime domain handlers
// ──────────────────────────────────────────────

func (c *Client) handleRuntimeEvaluate(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		Expression     string `json:"expression"`
		AwaitPromise   bool   `json:"awaitPromise"`
		ReturnByValue  bool   `json:"returnByValue"`
		ExecutionWorld string `json:"executionWorld"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	ownership := "none"
	if !p.ReturnByValue {
		ownership = "root"
	}

	// The bridge wraps async expressions in an IIFE that returns a Promise.
	// BiDi natively supports awaitPromise, so always await if the expression
	// looks like an async IIFE (from the bridge's awaitPromise wrapping).
	awaitPromise := p.AwaitPromise
	if strings.Contains(p.Expression, "(async () =>") {
		awaitPromise = true
	}

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"expression": p.Expression,
		"target": map[string]interface{}{
			"context": bidiCtx,
		},
		"awaitPromise":    awaitPromise,
		"resultOwnership": ownership,
	})
	result, err := c.sendBiDi(ctx, "script.evaluate", bidiParams)
	if err != nil {
		return nil, err
	}

	// Firefox reports a rejected promise (an async IIFE that throws) as a
	// degenerate remote value: type "object" with neither a value nor a
	// handle, and an empty realm. The real error is lost. Recover it by
	// re-running the expression inside a try/catch, then report it the way
	// Chrome does.
	if isDegenerateRemoteValue(result) {
		log.Printf("[bidi] degenerate result, recovering exception: %s", string(result)[:min(len(result), 300)])
		if exc, ok := c.recoverException(ctx, bidiCtx, p.Expression, awaitPromise); ok {
			return exc, nil
		}
	}
	return c.translateScriptResult(result), nil
}

// isDegenerateRemoteValue reports whether a script.evaluate response carries
// no usable value - Firefox's way of saying "this threw" without saying what.
func isDegenerateRemoteValue(result json.RawMessage) bool {
	var outer struct {
		Result json.RawMessage `json:"result"`
		Type   string          `json:"type"`
	}
	if err := json.Unmarshal(result, &outer); err != nil {
		return false
	}
	if outer.Type == "exception" || outer.Type == "error" {
		return true
	}
	var remote struct {
		Type   string          `json:"type"`
		Value  json.RawMessage `json:"value"`
		Handle string          `json:"handle"`
	}
	if err := json.Unmarshal(outer.Result, &remote); err != nil {
		return false
	}
	return remote.Type == "object" && remote.Handle == "" && len(remote.Value) == 0
}

// recoverException re-evaluates the expression inside a try/catch so the
// page's error message and stack can be reported.
func (c *Client) recoverException(ctx context.Context, bidiCtx, expression string, awaitPromise bool) (json.RawMessage, bool) {
	wrapped := fmt.Sprintf(`(async () => {
	try {
		await (%s);
		return null;
	} catch (e) {
		return {
			name: (e && e.name) || 'Error',
			message: (e && e.message) || String(e),
			stack: (e && e.stack) || ''
		};
	}
})()`, expression)

	params, _ := json.Marshal(map[string]interface{}{
		"expression":      wrapped,
		"target":          map[string]interface{}{"context": bidiCtx},
		"awaitPromise":    true,
		"resultOwnership": "none",
	})
	res, err := c.sendBiDi(ctx, "script.evaluate", params)
	if err != nil {
		return nil, false
	}

	var outer struct {
		Result json.RawMessage `json:"result"`
	}
	json.Unmarshal(res, &outer)
	var payload struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Stack   string `json:"stack"`
	}
	if err := json.Unmarshal(outer.Result, &payload); err != nil || payload.Message == "" {
		return nil, false
	}

	className := payload.Name
	if className == "" || className == "error" {
		className = "Error"
	}
	description := payload.Message
	if payload.Stack != "" {
		description += "\n" + payload.Stack
	}

	out, err := json.Marshal(map[string]interface{}{
		"result": map[string]interface{}{
			"type":        "object",
			"subtype":     "error",
			"className":   className,
			"description": description,
		},
		"exceptionDetails": map[string]interface{}{
			"exceptionId":  1,
			"text":         "Uncaught",
			"lineNumber":   0,
			"columnNumber": 0,
			"stackTrace":   map[string]interface{}{"callFrames": []interface{}{}},
			"exception": map[string]interface{}{
				"type":        "object",
				"subtype":     "error",
				"className":   className,
				"description": description,
			},
		},
	})
	if err != nil {
		return nil, false
	}
	return out, true
}

func (c *Client) handleRuntimeCallFunction(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		FunctionDeclaration string            `json:"functionDeclaration"`
		Args                []json.RawMessage `json:"args"`
		AwaitPromise        bool              `json:"awaitPromise"`
		ReturnByValue       bool              `json:"returnByValue"`
		ObjectID            string            `json:"objectId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	ownership := "none"
	if !p.ReturnByValue {
		ownership = "root"
	}

	// Chrome-parity text reading.
	//
	// agent-browser reads text with
	//
	//     function() { return this.innerText || this.textContent || ''; }
	//
	// Firefox's innerText omits the text of a collapsed <select>, so every
	// dropdown label silently disappears from `get text` - unlike Chrome.
	// Rewrite that exact declaration to use the Chrome-compatible helper.
	p.FunctionDeclaration = RewriteTextDeclaration(p.FunctionDeclaration)

	// Convert args to BiDi arguments.
	//
	// script.callFunction only accepts local value HANDLES as arguments -
	// serialized values ("type":"string","value":"x") are rejected by Firefox
	// with "invalid argument". Primitives therefore have to be materialised
	// into a handle first: evaluate the literal with resultOwnership "root"
	// and use the returned handle.
	bidiArgs := make([]map[string]interface{}, 0, len(p.Args))
	for _, arg := range p.Args {
		handle, err := c.toBiDiArgHandle(ctx, bidiCtx, arg)
		if err != nil {
			return nil, err
		}
		bidiArgs = append(bidiArgs, handle)
	}

	bidiParam := map[string]interface{}{
		"functionDeclaration": p.FunctionDeclaration,
		"target": map[string]interface{}{
			"context": bidiCtx,
		},
		"awaitPromise":    p.AwaitPromise,
		"resultOwnership": ownership,
		"arguments":       bidiArgs,
	}
	if p.ObjectID != "" {
		bidiParam["this"] = map[string]interface{}{
			"handle": p.ObjectID,
		}
	}

	raw, _ := json.Marshal(bidiParam)
	log.Printf("[bidi] script.callFunction: %s", string(raw)[:min(len(raw), 300)])
	result, err := c.sendBiDi(ctx, "script.callFunction", raw)
	if err != nil {
		log.Printf("[bidi] script.callFunction error: %v", err)
		return nil, err
	}
	log.Printf("[bidi] script.callFunction result: %s", string(result)[:min(len(result), 300)])
	return c.translateScriptResult(result), nil
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func (c *Client) handleRuntimeDisposeObject(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	// Skip script.disown for BiDi — it can cause Firefox to close the WebSocket
	// when handles are already invalid or from destroyed realms. BiDi manages
	// object lifetimes via realm destruction, so explicit disown is not needed.
	return json.RawMessage(`{}`), nil
}

func (c *Client) handleRuntimeGetObjectProperties(ctx context.Context, sessionID string, params json.RawMessage) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	var p struct {
		ObjectID string `json:"objectId"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}

	if p.ObjectID == "" {
		resp, _ := json.Marshal(map[string]interface{}{"result": []interface{}{}})
		return resp, nil
	}

	// Get array length first
	lenExpr := `function() { return typeof this.length === 'number' ? this.length : Object.keys(this).length; }`
	lenParams, _ := json.Marshal(map[string]interface{}{
		"functionDeclaration": lenExpr,
		"target":              map[string]interface{}{"context": bidiCtx},
		"this":                map[string]interface{}{"handle": p.ObjectID},
		"awaitPromise":        false,
		"resultOwnership":     "none",
	})
	lenResult, err := c.sendBiDi(ctx, "script.callFunction", lenParams)
	if err != nil {
		resp, _ := json.Marshal(map[string]interface{}{"result": []interface{}{}})
		return resp, nil
	}

	var lenOuter struct {
		Result struct {
			Type  string          `json:"type"`
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	json.Unmarshal(lenResult, &lenOuter)
	var length int
	json.Unmarshal(lenOuter.Result.Value, &length)

	// Get each element as an individual handle
	properties := make([]map[string]interface{}, 0, length+1)
	for i := 0; i < length; i++ {
		elemExpr := fmt.Sprintf(`function() { return this[%d]; }`, i)
		elemParams, _ := json.Marshal(map[string]interface{}{
			"functionDeclaration": elemExpr,
			"target":              map[string]interface{}{"context": bidiCtx},
			"this":                map[string]interface{}{"handle": p.ObjectID},
			"awaitPromise":        false,
			"resultOwnership":     "root",
		})
		elemResult, err := c.sendBiDi(ctx, "script.callFunction", elemParams)
		if err != nil {
			continue
		}

		translated := c.translateScriptResult(elemResult)
		var juggler struct {
			Result json.RawMessage `json:"result"`
		}
		json.Unmarshal(translated, &juggler)

		properties = append(properties, map[string]interface{}{
			"name":         fmt.Sprintf("%d", i),
			"value":        juggler.Result,
			"configurable": true,
			"enumerable":   true,
			"writable":     true,
			"isOwn":        true,
		})
	}

	// Add length property
	properties = append(properties, map[string]interface{}{
		"name":         "length",
		"value":        map[string]interface{}{"type": "number", "value": length},
		"configurable": true,
		"enumerable":   false,
		"writable":     true,
		"isOwn":        true,
	})

	resp, _ := json.Marshal(map[string]interface{}{
		"result": properties,
	})
	return resp, nil
}

// ──────────────────────────────────────────────
// Accessibility domain handlers
// ──────────────────────────────────────────────

func (c *Client) handleGetFullAXTree(ctx context.Context, sessionID string) (json.RawMessage, error) {
	bidiCtx := c.resolveContext(sessionID)
	// BiDi doesn't have a native AX tree method - derive one from the DOM.
	// See ax_firefox.go for why the Chrome-only computedRole/computedName
	// properties cannot be used here.
	script := firefoxAXScript

	bidiParams, _ := json.Marshal(map[string]interface{}{
		"functionDeclaration": script,
		"target": map[string]interface{}{
			"context": bidiCtx,
		},
		"awaitPromise":    false,
		"resultOwnership": "none",
	})
	result, err := c.sendBiDi(ctx, "script.callFunction", bidiParams)
	if err != nil {
		return nil, err
	}

	// Extract the string value from the BiDi result
	var bidiResult struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	json.Unmarshal(result, &bidiResult)

	if bidiResult.Result.Type == "string" {
		return json.RawMessage(bidiResult.Result.Value), nil
	}
	return result, nil
}

// ──────────────────────────────────────────────
// BiDi transport layer
// ──────────────────────────────────────────────

// sendBiDi sends a raw BiDi call and waits for the response.
func (c *Client) sendBiDi(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	id := int(c.nextID.Add(1))

	msg := &Message{
		ID:     id,
		Method: method,
		Params: params,
	}

	ch := make(chan *Message, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()

	if err := c.transport.Send(msg); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			log.Printf("[bidi] sendBiDi error branch: code=%q message=%q", resp.Error.Code, resp.Error.Message)
			// A script that threw: Firefox reports it as a BiDi error whose
			// code is the generic "unknown error" and whose message carries
			// the page's exception. Chrome instead answers with a successful
			// result that has exceptionDetails, which is what makes clients
			// print "Evaluation error: <text>". Do the same.
			if resp.Error.Code == "unknown error" && strings.Contains(resp.Error.Message, "exception") {
				return buildExceptionResult(resp.Error.Message), nil
			}
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("bidi call %s: %w", method, ctx.Err())
	case <-c.done:
		return nil, fmt.Errorf("bidi client closed")
	}
}

// readLoop reads messages from the transport and dispatches them.
func (c *Client) readLoop() {
	for {
		data, err := c.transport.Receive()
		if err != nil {
			select {
			case <-c.done:
				return
			default:
				// Previously this error was swallowed, which made a dead
				// BiDi connection look like "bidi client closed" with no
				// indication of why. Log the real cause.
				log.Printf("[bidi] transport read error, closing client: %v", err)
				c.Close()
				return
			}
		}

		var msg Message
		if err := json.Unmarshal(data, &msg); err != nil {
			// A frame we cannot parse (typically a BiDi error response, whose
			// "error" field is a string rather than an object) must not kill
			// the connection - drop it and keep reading.
			log.Printf("[bidi] dropping unparsable frame (%d bytes): %v :: %s", len(data), err, truncateForLog(data))
			continue
		}
		// The error detail lives next to the error code, not inside it.
		if msg.Error != nil && msg.Error.Message == "" && msg.Message != "" {
			msg.Error.Message = msg.Message
		}
		if bytes.Contains(data, []byte("exceptionDetails")) {
			log.Printf("[bidi] exception frame: %s", string(data)[:min(len(data), 500)])
		}

		if msg.IsResponse() {
			if msg.Error != nil {
				// BiDi error codes are terse ("unknown error"); the useful
				// detail lives in the message/stacktrace of the same frame.
				log.Printf("[bidi] error response: %s", string(data)[:min(len(data), 600)])
			}
			c.pendingMu.Lock()
			ch, ok := c.pending[msg.ID]
			if ok {
				delete(c.pending, msg.ID)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- &msg
			}
		} else if msg.IsEvent() {
			c.handleBiDiEvent(&msg)
		}
	}
}

// ──────────────────────────────────────────────
// Event translation (BiDi → Juggler)
// ──────────────────────────────────────────────

func (c *Client) handleBiDiEvent(msg *Message) {
	var params map[string]interface{}
	if msg.Params != nil {
		json.Unmarshal(msg.Params, &params)
	}

	// Record the event as a Chrome-style trace slice while tracing is active.
	// This gives trace/profiler real data (navigations and network activity)
	// instead of an empty file.
	c.traceMu.Lock()
	active := c.traceActive
	c.traceMu.Unlock()
	if active {
		traceEvent, _ := json.Marshal(map[string]interface{}{
			"name":     msg.Method,
			"ph":       "i",
			"ts":       time.Now().UnixNano() / 1000,
			"pid":      1,
			"tid":      1,
			"args":     params,
			"cat":      "bidi",
		})
		c.recordBidiTraceEvent(traceEvent)
	}

	switch msg.Method {
	case "browsingContext.contextCreated":
		c.onContextCreated(params)
	case "browsingContext.contextDestroyed":
		c.onContextDestroyed(params)
	case "browsingContext.navigationStarted":
		// Translate BiDi navigation params to Juggler format
		navParams, _ := json.Marshal(map[string]interface{}{
			"frameId":      extractString(params, "context"),
			"url":          extractString(params, "url"),
			"navigationId": extractString(params, "navigation"),
		})
		c.emitJugglerEvent("Page.navigationCommitted", c.contextToSession(params), navParams)
	case "browsingContext.load":
		c.emitPageEventFired("load", params)
	case "browsingContext.domContentLoaded":
		c.emitPageEventFired("DOMContentLoaded", params)
	case "browsingContext.userPromptOpened":
		c.emitJugglerEvent("Page.dialogOpened", c.contextToSession(params), params)
	case "browsingContext.userPromptClosed":
		c.emitJugglerEvent("Page.dialogClosed", c.contextToSession(params), params)
	case "script.realmCreated":
		c.onRealmCreated(params)
	case "script.realmDestroyed":
		c.onRealmDestroyed(params)
	case "script.message":
		c.onScriptMessage(params)
	case "log.entryAdded":
		c.onLogEntryAdded(params)
	case "network.beforeRequestSent":
		c.emitJugglerEvent("Network.requestWillBeSent", c.contextToSession(params), c.bidiRequestParams(params))
	case "network.responseStarted":
		// The status code arrives here; Chrome reports it through
		// Network.responseReceived.
		c.emitJugglerEvent("Network.responseReceived", c.contextToSession(params), c.bidiResponseParams(params))
	case "network.responseCompleted":
		session := c.contextToSession(params)
		respParams := c.bidiResponseParams(params)
		c.emitJugglerEvent("Network.requestFinished", session, respParams)
		// Chrome reports the status through Network.responseReceived; without
		// it `network requests` shows no status code.
		c.emitJugglerEvent("Network.responseReceived", session, respParams)
	default:
		log.Printf("[bidi] unhandled event: %s", msg.Method)
	}
}

// bidiRequestID builds a stable identifier for a BiDi network event. BiDi
// does not expose a per-request id (only a navigation id for navigations), so
// the same key has to be derivable from both the request and the response
// event - otherwise the two could not be correlated.
func bidiRequestID(params map[string]interface{}) string {
	seed := ""
	if nav, ok := params["navigation"].(string); ok && nav != "" {
		seed = "nav:" + nav
	} else {
		url, method := "", ""
		if req, ok := params["request"].(map[string]interface{}); ok {
			url, _ = req["url"].(string)
			method, _ = req["method"].(string)
		}
		seed = "req:" + method + ":" + url
	}

	// Chrome uses a 32-character uppercase hex id. BiDi exposes no id, so
	// derive a stable one from the request's identity: the same value must be
	// produced for beforeRequestSent and responseCompleted so they correlate.
	sum := md5.Sum([]byte(seed))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// bidiHeaderValue reads a BiDi header value, which is either a plain string
// or a {"type":"string","value":"..."} object.
func bidiHeaderValue(raw interface{}) string {
	switch v := raw.(type) {
	case string:
		return v
	case map[string]interface{}:
		if s, ok := v["value"].(string); ok {
			return s
		}
	}
	return ""
}

// bidiRequestParams converts a BiDi network.beforeRequestSent event into the
// Juggler-shaped parameters the bridge expects. Without this the CDP
// Network.requestWillBeSent event carried an empty url/method, so
// `agent-browser network requests` listed blank entries.
func (c *Client) bidiRequestParams(params map[string]interface{}) json.RawMessage {
	out := map[string]interface{}{}
	out["requestId"] = bidiRequestID(params)
	if nav, ok := params["navigation"]; ok && nav != nil {
		out["isNavigationRequest"] = true
	}
	if ts, ok := params["timestamp"].(float64); ok {
		out["timestamp"] = ts
	}
	if req, ok := params["request"].(map[string]interface{}); ok {
		if u, ok := req["url"].(string); ok {
			out["url"] = u
		}
		if m, ok := req["method"].(string); ok {
			out["method"] = m
		}
		// BiDi headers are a list of {name,value}; Juggler's are a map.
		headers := map[string]string{}
		if list, ok := req["headers"].([]interface{}); ok {
			for _, h := range list {
				hm, ok := h.(map[string]interface{})
				if !ok {
					continue
				}
				name, _ := hm["name"].(string)
				if name != "" {
					headers[name] = bidiHeaderValue(hm["value"])
				}
			}
		}
		out["headers"] = headers
		if dest, ok := req["destination"].(string); ok && dest != "" {
			out["destination"] = dest
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

// bidiResponseParams converts a BiDi network.responseCompleted event into the
// Juggler-shaped parameters for Network.requestFinished and
// Network.responseReceived.
func (c *Client) bidiResponseParams(params map[string]interface{}) json.RawMessage {
	out := map[string]interface{}{}
	out["requestId"] = bidiRequestID(params)
	// The status lives in the nested "response" object.
	if resp, ok := params["response"].(map[string]interface{}); ok {
		if code, ok := resp["status"].(float64); ok {
			out["status"] = int(code)
		}
		if text, ok := resp["statusText"].(string); ok {
			out["statusText"] = text
		}
		if u, ok := resp["url"].(string); ok {
			out["url"] = u
			out["responseURL"] = u
		}
		if mime, ok := resp["mimeType"].(string); ok {
			out["mimeType"] = mime
		}
		headers := map[string]string{}
		if list, ok := resp["headers"].([]interface{}); ok {
			for _, h := range list {
				hm, ok := h.(map[string]interface{})
				if !ok {
					continue
				}
				name, _ := hm["name"].(string)
				if name != "" {
					headers[name] = bidiHeaderValue(hm["value"])
				}
			}
		}
		out["headers"] = headers
	}
	if ts, ok := params["timestamp"].(float64); ok {
		out["timestamp"] = ts
	}
	if req, ok := params["request"].(map[string]interface{}); ok {
		if u, ok := req["url"].(string); ok {
			if _, exists := out["url"]; !exists {
				out["url"] = u
				out["responseURL"] = u
			}
		}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return json.RawMessage("{}")
	}
	return raw
}

func (c *Client) onContextCreated(params map[string]interface{}) {
	ctxID, _ := params["context"].(string)
	if ctxID == "" {
		return
	}

	c.contextMu.Lock()
	c.contextMap[ctxID] = ctxID
	c.contextMu.Unlock()

	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"sessionId": ctxID,
		"targetInfo": map[string]interface{}{
			"type":             "page",
			"targetId":         ctxID,
			"browserContextId": extractString(params, "userContext"),
			"url":              extractString(params, "url"),
		},
	})
	c.emitJugglerEvent("Browser.attachedToTarget", "", jugglerParams)
}

func (c *Client) onContextDestroyed(params map[string]interface{}) {
	ctxID, _ := params["context"].(string)
	if ctxID == "" {
		return
	}

	c.contextMu.Lock()
	delete(c.contextMap, ctxID)
	c.contextMu.Unlock()

	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"sessionId": ctxID,
		"targetId":  ctxID,
	})
	c.emitJugglerEvent("Browser.detachedFromTarget", "", jugglerParams)
}

func (c *Client) onRealmCreated(params map[string]interface{}) {
	realmID, _ := params["realm"].(string)
	ctxID := extractString(params, "context")

	if realmID != "" && ctxID != "" {
		c.contextMu.Lock()
		c.realmMap[realmID] = ctxID
		c.contextMu.Unlock()
	}

	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"executionContextId": realmID,
		"auxData": map[string]interface{}{
			"frameId": ctxID,
		},
	})
	sessionID := ctxID
	c.emitJugglerEvent("Runtime.executionContextCreated", sessionID, jugglerParams)
}

func (c *Client) onRealmDestroyed(params map[string]interface{}) {
	realmID, _ := params["realm"].(string)

	c.contextMu.Lock()
	ctxID := c.realmMap[realmID]
	delete(c.realmMap, realmID)
	c.contextMu.Unlock()

	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"executionContextId": realmID,
	})
	c.emitJugglerEvent("Runtime.executionContextDestroyed", ctxID, jugglerParams)
}

func (c *Client) onScriptMessage(params map[string]interface{}) {
	ctxID := extractString(params, "context")
	jugglerParams, _ := json.Marshal(params)
	c.emitJugglerEvent("Runtime.console", ctxID, jugglerParams)
}

func (c *Client) onLogEntryAdded(params map[string]interface{}) {
	// BiDi log.entryAdded: {level, source: {realm, context}, text, timestamp, type}
	// Only forward console-type log entries, not javascript errors
	logType := extractString(params, "type")
	if logType != "console" {
		return
	}

	source, _ := params["source"].(map[string]interface{})
	ctxID := ""
	if source != nil {
		ctxID = extractString(source, "context")
	}
	level := extractString(params, "level")
	text := extractString(params, "text")

	// Map BiDi log level to CDP console type
	// BiDi uses "info" for console.log — map to CDP "log" type
	consoleType := "log"
	switch level {
	case "error":
		consoleType = "error"
	case "warn", "warning":
		consoleType = "warning"
	case "debug":
		consoleType = "debug"
	case "info":
		consoleType = "log" // console.log shows as "info" in BiDi
	}

	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"type": consoleType,
		"args": []map[string]interface{}{
			{"type": "string", "value": text},
		},
	})
	c.emitJugglerEvent("Runtime.console", ctxID, jugglerParams)
}

func (c *Client) onNetworkBeforeRequestSent(params map[string]interface{}) {
	sessionID := c.contextToSession(params)

	// Extract request info from BiDi format
	request, _ := params["request"].(map[string]interface{})
	requestID := extractString(request, "request")
	url := extractString(request, "url")
	method := extractString(request, "method")
	contextID := extractString(params, "context")

	// Emit Network.requestWillBeSent in Juggler format
	jugglerReqParams, _ := json.Marshal(map[string]interface{}{
		"requestId":           requestID,
		"frameId":             contextID,
		"url":                 url,
		"method":              method,
		"headers":             map[string]string{},
		"isNavigationRequest": params["navigation"] != nil,
	})
	c.emitJugglerEvent("Network.requestWillBeSent", sessionID, jugglerReqParams)
}

func (c *Client) emitPageEventFired(name string, params map[string]interface{}) {
	sessionID := c.contextToSession(params)
	// Include frameId — the bridge's event handler needs it for lifecycle events
	contextID := extractString(params, "context")
	jugglerParams, _ := json.Marshal(map[string]interface{}{
		"name":    name,
		"frameId": contextID, // BiDi context ID serves as frame ID
	})
	c.emitJugglerEvent("Page.eventFired", sessionID, jugglerParams)
}

func (c *Client) emitJugglerEvent(jugglerEvent string, sessionID string, params interface{}) {
	var raw json.RawMessage
	switch v := params.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	case map[string]interface{}:
		raw, _ = json.Marshal(v)
	default:
		raw, _ = json.Marshal(v)
	}

	c.handlerMu.RLock()
	handlers := c.handlers[jugglerEvent]
	c.handlerMu.RUnlock()

	if len(handlers) == 0 {
		log.Printf("[bidi] no handler for translated event: %s (session=%s)", jugglerEvent, sessionID)
		return
	}
	for _, h := range handlers {
		h(sessionID, raw)
	}
}

// ──────────────────────────────────────────────
// Helpers
// ──────────────────────────────────────────────

// resolveContext maps a Juggler sessionID to a BiDi browsing context ID.
func (c *Client) resolveContext(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	c.contextMu.RLock()
	defer c.contextMu.RUnlock()
	if ctx, ok := c.contextMap[sessionID]; ok {
		return ctx
	}
	// sessionID might already be a BiDi context ID
	return sessionID
}

// contextToSession extracts the context field from BiDi event params and returns
// the corresponding Juggler sessionID.
func (c *Client) contextToSession(params map[string]interface{}) string {
	ctxID, _ := params["context"].(string)
	if ctxID == "" {
		return ""
	}
	// In our mapping, sessionID == contextID
	return ctxID
}

// translateScriptResult converts BiDi script result format to Juggler result format.
// BiDi returns: {realm: "...", result: {type: "number", value: 2}, type: "success"}
// We need to produce Juggler-style: {executionContextId: "...", result: {type: "number", value: 2}}
func (c *Client) translateScriptResult(result json.RawMessage) json.RawMessage {
	var bidiOuter struct {
		Realm           string          `json:"realm"`
		Result          json.RawMessage `json:"result"`
		Type            string          `json:"type"`
		ExceptionDetails json.RawMessage `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(result, &bidiOuter); err != nil {
		return result
	}

	// A script that threw: Firefox reports it either as type "exception" or,
	// for a rejected promise, as a successful response that still carries a
	// top-level exceptionDetails member next to a degenerate result. Chrome
	// instead fails the Runtime.evaluate call with the exception text, and
	// clients rely on that (a thrown script must not look like an undefined
	// result).
	if bidiOuter.Type == "exception" || len(bidiOuter.ExceptionDetails) > 0 {
		var details struct {
			Text       string `json:"text"`
			StackTrace any    `json:"stackTrace"`
			Exception  struct {
				Type        string `json:"type"`
				Subtype     string `json:"subtype"`
				ClassName   string `json:"className"`
				Description string `json:"description"`
			} `json:"exception"`
		}
		json.Unmarshal(bidiOuter.ExceptionDetails, &details)
		if details.Text == "" {
			details.Text = "Uncaught exception"
		}
		className := details.Exception.ClassName
		if className == "" {
			className = details.Exception.Type
		}
		if className == "" || className == "error" {
			className = "Error"
		}
		description := details.Exception.Description
		if description == "" {
			description = details.Text
		}
		description = appendStack(description, details.StackTrace)
		out, err := json.Marshal(map[string]interface{}{
			"executionContextId": bidiOuter.Realm,
			"result": map[string]interface{}{
				"type":        "object",
				"subtype":     "error",
				"className":   className,
				"description": description,
			},
			"exceptionDetails": map[string]interface{}{
				"exceptionId":  1,
				"text":         "Uncaught",
				"lineNumber":   0,
				"columnNumber": 0,
				"stackTrace":   details.StackTrace,
				"exception": map[string]interface{}{
					"type":        "object",
					"subtype":     "error",
					"className":   className,
					"description": description,
				},
			},
		})
		if err == nil {
			return out
		}
		return result
	}

	// Parse the BiDi remote value (this is the actual {type, value, handle} object)
	var remoteValue struct {
		Type   string          `json:"type"`
		Value  json.RawMessage `json:"value"`
		Handle string          `json:"handle"`
	}
	if err := json.Unmarshal(bidiOuter.Result, &remoteValue); err != nil {
		return result
	}

	// Map to Juggler-style result
	jugglerResult := map[string]interface{}{
		"executionContextId": bidiOuter.Realm,
	}

	switch remoteValue.Type {
	case "undefined":
		jugglerResult["result"] = map[string]interface{}{"type": "undefined"}
	case "null":
		jugglerResult["result"] = map[string]interface{}{"type": "null"}
	case "string":
		var s string
		json.Unmarshal(remoteValue.Value, &s)
		jugglerResult["result"] = map[string]interface{}{"type": "string", "value": s}
	case "number":
		var n json.Number
		json.Unmarshal(remoteValue.Value, &n)
		jugglerResult["result"] = map[string]interface{}{"type": "number", "value": n}
	case "boolean":
		var b bool
		json.Unmarshal(remoteValue.Value, &b)
		jugglerResult["result"] = map[string]interface{}{"type": "boolean", "value": b}
	case "node", "htmlelement":
		// BiDi "node" maps to CDP "object" with subtype "node"
		obj := map[string]interface{}{
			"type":    "object",
			"subtype": "node",
		}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		if remoteValue.Value != nil {
			obj["value"] = remoteValue.Value
		}
		jugglerResult["result"] = obj
	case "array", "nodelist", "htmlcollection":
		// BiDi arrays/collections map to CDP "object" with subtype "array"
		obj := map[string]interface{}{
			"type":    "object",
			"subtype": "array",
		}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		// When returnByValue is true (no handle), convert BiDi serialized value to plain JSON
		if remoteValue.Handle == "" && remoteValue.Value != nil {
			obj["value"] = bidiValueToPlain(bidiOuter.Result)
		}
		jugglerResult["result"] = obj
	case "object", "map", "set", "window":
		obj := map[string]interface{}{"type": "object"}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		// When returnByValue is true (no handle), convert BiDi serialized value to plain JSON
		if remoteValue.Handle == "" && remoteValue.Value != nil {
			obj["value"] = bidiValueToPlain(bidiOuter.Result)
		}
		jugglerResult["result"] = obj
	case "error":
		// A rejected promise (or a thrown script evaluated with awaitPromise)
		// comes back as an "error" remote value. Chrome reports the same
		// situation as an object with subtype "error" plus exceptionDetails,
		// so build the same thing - otherwise the message is lost and the
		// client just sees an empty object.
		var ex struct {
			Name    string `json:"name"`
			Message string `json:"message"`
			Stack   string `json:"stack"`
		}
		json.Unmarshal(remoteValue.Value, &ex)
		className := ex.Name
		if className == "" {
			className = "Error"
		}
		if className == "error" {
			className = "Error"
		}
		description := ex.Message
		if description == "" {
			description = className
		}
		if ex.Stack != "" {
			description += "\n" + ex.Stack
		}
		obj := map[string]interface{}{
			"type":        "object",
			"subtype":     "error",
			"className":   className,
			"description": description,
		}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		jugglerResult["result"] = obj
		jugglerResult["exceptionDetails"] = map[string]interface{}{
			"exceptionId":  1,
			"text":         "Uncaught",
			"lineNumber":   0,
			"columnNumber": 0,
			"stackTrace":   map[string]interface{}{"callFrames": []interface{}{}},
			"exception": map[string]interface{}{
				"type":        "object",
				"subtype":     "error",
				"className":   className,
				"description": description,
			},
		}
	case "generator", "proxy", "promise", "typedarray", "arraybuffer", "regexp",
		"date", "weakmap", "weakset", "iterator", "weakref":
		obj := map[string]interface{}{"type": "object"}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		jugglerResult["result"] = obj
	default:
		obj := map[string]interface{}{"type": remoteValue.Type}
		if remoteValue.Handle != "" {
			obj["objectId"] = remoteValue.Handle
		}
		jugglerResult["result"] = obj
	}

	resp, _ := json.Marshal(jugglerResult)
	return resp
}

// toBiDiArg converts a Juggler/CDP argument to a BiDi serialized value.
// CDP args come as {value: X} or {objectId: "..."} — no explicit type field.
// toBiDiArgHandle converts a CDP callFunction argument into a BiDi local
// value handle. Object arguments already carry an objectId (a handle);
// primitives are materialised by evaluating the literal with root ownership.
func (c *Client) toBiDiArgHandle(ctx context.Context, bidiCtx string, raw json.RawMessage) (map[string]interface{}, error) {
	var arg struct {
		Type     string          `json:"type"`
		Value    json.RawMessage `json:"value"`
		ObjectID string          `json:"objectId"`
	}
	if err := json.Unmarshal(raw, &arg); err != nil {
		return nil, fmt.Errorf("bidi: bad callFunction argument: %w", err)
	}

	if arg.ObjectID != "" {
		return map[string]interface{}{"handle": arg.ObjectID}, nil
	}

	// Build a JS literal for the value.
	literal := "undefined"
	switch arg.Type {
	case "string":
		var s string
		if json.Unmarshal(arg.Value, &s) == nil {
			encoded, _ := json.Marshal(s)
			literal = string(encoded)
		}
	case "number":
		var n float64
		if json.Unmarshal(arg.Value, &n) == nil {
			literal = strings.TrimSuffix(strings.TrimRight(fmt.Sprintf("%f", n), "0"), ".")
		}
	case "boolean":
		var b bool
		if json.Unmarshal(arg.Value, &b) == nil {
			literal = "false"
			if b {
				literal = "true"
			}
		}
	case "null":
		literal = "null"
	case "undefined":
		literal = "undefined"
	default:
		// Unknown or missing type: try to use the raw JSON as a literal.
		if len(arg.Value) > 0 {
			literal = string(arg.Value)
		}
	}

	// agent-browser 0.45+ passes primitive arguments to Runtime.callFunctionOn.
	// BiDi only returns a root handle for objects, so a primitive literal yields
	// no handle. Keep the equivalent serialized RemoteValue as a fallback:
	// script.callFunction accepts both handles and RemoteValues.
	serialized := c.toBiDiArg(raw)

	evalParams, _ := json.Marshal(map[string]interface{}{
		"expression":      literal,
		"target":          map[string]interface{}{"context": bidiCtx},
		"awaitPromise":    false,
		"resultOwnership": "root",
	})
	res, err := c.sendBiDi(ctx, "script.evaluate", evalParams)
	if err != nil {
		return nil, fmt.Errorf("bidi: materialise callFunction argument: %w", err)
	}

	var out struct {
		Result struct {
			Handle string `json:"handle"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res, &out); err != nil || out.Result.Handle == "" {
		if serialized != nil {
			return serialized, nil
		}
		return nil, fmt.Errorf("bidi: could not materialise callFunction argument %s", literal)
	}
	return map[string]interface{}{"handle": out.Result.Handle}, nil
}

func (c *Client) toBiDiArg(raw json.RawMessage) map[string]interface{} {
	var arg struct {
		Type     string          `json:"type"`
		Value    json.RawMessage `json:"value"`
		ObjectID string          `json:"objectId"`
	}
	if err := json.Unmarshal(raw, &arg); err != nil {
		return map[string]interface{}{"type": "undefined"}
	}

	if arg.ObjectID != "" {
		return map[string]interface{}{"handle": arg.ObjectID}
	}

	// If we have an explicit type, use it
	if arg.Type != "" {
		switch arg.Type {
		case "string":
			var s string
			json.Unmarshal(arg.Value, &s)
			return map[string]interface{}{"type": "string", "value": s}
		case "number":
			var n float64
			json.Unmarshal(arg.Value, &n)
			return map[string]interface{}{"type": "number", "value": n}
		case "boolean":
			var b bool
			json.Unmarshal(arg.Value, &b)
			return map[string]interface{}{"type": "boolean", "value": b}
		case "null":
			return map[string]interface{}{"type": "null"}
		case "undefined":
			return map[string]interface{}{"type": "undefined"}
		case "bigint":
			var s string
			json.Unmarshal(arg.Value, &s)
			return map[string]interface{}{"type": "bigint", "value": s}
		}
	}

	// CDP-style args: {value: X} — infer type from the value
	if arg.Value != nil {
		var v interface{}
		json.Unmarshal(arg.Value, &v)
		switch tv := v.(type) {
		case string:
			return map[string]interface{}{"type": "string", "value": tv}
		case float64:
			return map[string]interface{}{"type": "number", "value": tv}
		case bool:
			return map[string]interface{}{"type": "boolean", "value": tv}
		case nil:
			return map[string]interface{}{"type": "null"}
		default:
			// Complex value — serialize as channel value
			return map[string]interface{}{"type": "object", "value": v}
		}
	}

	// Last resort: try to infer from the raw JSON itself
	var v interface{}
	json.Unmarshal(raw, &v)
	switch tv := v.(type) {
	case string:
		return map[string]interface{}{"type": "string", "value": tv}
	case float64:
		return map[string]interface{}{"type": "number", "value": tv}
	case bool:
		return map[string]interface{}{"type": "boolean", "value": tv}
	default:
		return map[string]interface{}{"type": "undefined"}
	}
}

// bidiValueToPlain recursively converts a BiDi serialized value to a plain Go value.
// BiDi: {type: "array", value: [{type: "number", value: 1}, ...]}
// Plain: [1, ...]
func bidiValueToPlain(raw json.RawMessage) interface{} {
	var entry struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}
	if json.Unmarshal(raw, &entry) != nil {
		return nil
	}

	switch entry.Type {
	case "string":
		var s string
		json.Unmarshal(entry.Value, &s)
		return s
	case "number":
		var n float64
		json.Unmarshal(entry.Value, &n)
		return n
	case "boolean":
		var b bool
		json.Unmarshal(entry.Value, &b)
		return b
	case "null":
		return nil
	case "undefined":
		return nil
	case "array", "nodelist", "htmlcollection":
		var items []json.RawMessage
		json.Unmarshal(entry.Value, &items)
		result := make([]interface{}, len(items))
		for i, item := range items {
			result[i] = bidiValueToPlain(item)
		}
		return result
	case "object", "map":
		// BiDi objects serialize as [[key, value], [key, value], ...]
		var pairs []json.RawMessage
		if json.Unmarshal(entry.Value, &pairs) == nil {
			result := map[string]interface{}{}
			for _, pair := range pairs {
				var kv []json.RawMessage
				if json.Unmarshal(pair, &kv) == nil && len(kv) == 2 {
					var key string
					json.Unmarshal(kv[0], &key)
					if key == "" {
						// Try as {type: "string", value: "key"}
						var keyEntry struct {
							Value string `json:"value"`
						}
						json.Unmarshal(kv[0], &keyEntry)
						key = keyEntry.Value
					}
					result[key] = bidiValueToPlain(kv[1])
				}
			}
			return result
		}
		return nil
	default:
		return nil
	}
}

// extractString safely extracts a string field from a map.
func extractString(m map[string]interface{}, key string) string {
	v, _ := m[key].(string)
	return v
}

// Ensure base64 import is used (for screenshot data handling if needed).
var _ = base64.StdEncoding

// Ensure strings import is used.
var _ = strings.HasPrefix
