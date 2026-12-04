package bridge

import (
	"encoding/json"
	"log"
	"strings"
	"sync"

	"github.com/VulpineOS/foxbridge/pkg/backend"
	"github.com/VulpineOS/foxbridge/pkg/cdp"
)

const syntheticDefaultBrowserContextID = "vulpine-default-context"

// requestMeta is the identity of a request seen on the wire. BiDi does not
// expose response bodies, so Network.getResponseBody re-fetches safe GETs.
type requestMeta struct {
	Method       string
	URL          string
	IsNavigation bool
}

// Bridge translates CDP messages to Juggler protocol calls.
type Bridge struct {
	backend    backend.Backend
	isBiDi     bool // true when using BiDi backend (disables $eval combine pattern)
	sessions   *cdp.SessionManager
	server     *cdp.Server
	autoAttach *autoAttachState
	// ctxMap maps numeric CDP execution context IDs to Juggler execution context ID strings
	ctxMapMu   sync.RWMutex
	ctxMap     map[int]string // cdpContextID → jugglerContextID
	ctxCounter int            // monotonic counter for execution context IDs
	// loaderMap tracks the last loaderId per CDP session for lifecycle event consistency
	loaderMapMu sync.RWMutex
	loaderMap   map[string]string // cdpSessionID → last loaderId
	// latestCtx tracks the most recent Juggler execution context per session
	latestCtxMu sync.RWMutex
	latestCtx   map[string]string // jugglerSessionID → latest executionContextId
	// isolatedWorlds tracks isolated world names per CDP session for re-emission after navigation
	isolatedWorldsMu sync.RWMutex
	isolatedWorlds   map[string][]isolatedWorldInfo // cdpSessionID → list of isolated worlds
	// nodeObjects maps backendNodeId → objectId for DOM.describeNode/resolveNode round-trips
	nodeObjectsMu sync.RWMutex
	nodeObjects   map[int]string // backendNodeId → objectId
	// focusedObjects maps a CDP session to the objectId of the element the
	// client last focused. Input.insertText needs it: Firefox only delivers
	// key events to a focused window, and a headless window is not focused,
	// so the text has to be inserted into the element directly.
	focusedObjectsMu sync.RWMutex
	focusedObjects   map[string]string // sessionID → objectId
	// lastQuerySelector tracks the last intercepted CSS selector per session
	// so we can combine querySelector + userFn into a single evaluate for $eval
	lastQueryMu    sync.RWMutex
	lastQuery      map[string]string // cdpSessionID → CSS selector
	lastQueryAll   map[string]bool   // cdpSessionID → true if querySelectorAll
	lastQuerySkips map[string]int    // cdpSessionID → remaining calls to skip before user fn
	// lastDialogID tracks the last dialog ID per CDP session for handleDialog
	lastDialogMu sync.Mutex
	lastDialog   map[string]string // cdpSessionID → dialogId
	// requestMeta maps CDP request ids to method+url for getResponseBody.
	requestMetaMu sync.RWMutex
	requestMeta   map[string]requestMeta
	// pdfStreams stores PDF data for IO.read streaming
	pdfStreamsMu sync.Mutex
	pdfStreams   map[string]string // streamHandle → base64 data
	// pendingContextClear tracks sessions that had executionContextsCleared.
	// The next executionContextCreated should trigger isolated world re-emission.
	pendingContextClearMu sync.Mutex
	pendingContextClear   map[string]bool // cdpSessionID → true
	// deterministicScript is injected into page sessions when deterministic mode is enabled.
	deterministicMu      sync.RWMutex
	deterministicScript  string
	deterministicApplied map[string]bool // cdpSessionID → script installed
}

func (b *Bridge) cdpBrowserContextID(id string) string {
	if id != "" {
		return id
	}
	return syntheticDefaultBrowserContextID
}

func (b *Bridge) isSyntheticDefaultBrowserContextID(id string) bool {
	return id == "" || id == syntheticDefaultBrowserContextID
}

func (b *Bridge) setJugglerBrowserContext(params map[string]interface{}, id string) {
	if b.isSyntheticDefaultBrowserContextID(id) {
		return
	}
	params["browserContextId"] = id
}

// New creates a new Bridge. Set isBiDi to true when using the BiDi backend.
func New(b backend.Backend, sessions *cdp.SessionManager, server *cdp.Server, isBiDi ...bool) *Bridge {
	bidi := len(isBiDi) > 0 && isBiDi[0]
	_ = bidi
	return &Bridge{
		backend:              b,
		isBiDi:               bidi,
		sessions:             sessions,
		server:               server,
		autoAttach:           newAutoAttachState(),
		ctxMap:               make(map[int]string),
		ctxCounter:           100,
		loaderMap:            make(map[string]string),
		latestCtx:            make(map[string]string),
		isolatedWorlds:       make(map[string][]isolatedWorldInfo),
		nodeObjects:          make(map[int]string),
		focusedObjects:       make(map[string]string),
		lastQuery:            make(map[string]string),
		lastQueryAll:         make(map[string]bool),
		lastQuerySkips:       make(map[string]int),
		lastDialog:           make(map[string]string),
		requestMeta:          make(map[string]requestMeta),
		pdfStreams:           make(map[string]string),
		pendingContextClear:  make(map[string]bool),
		deterministicApplied: make(map[string]bool),
	}
}

// HandleMessage dispatches an incoming CDP message to the appropriate domain handler.
func (b *Bridge) HandleMessage(conn *cdp.Connection, msg *cdp.Message) {
	method := msg.Method

	var result json.RawMessage
	var cdpErr *cdp.Error

	switch {
	case strings.HasPrefix(method, "Target."):
		result, cdpErr = b.handleTarget(conn, msg)
	case strings.HasPrefix(method, "Page."):
		result, cdpErr = b.handlePage(conn, msg)
	case strings.HasPrefix(method, "Runtime."):
		result, cdpErr = b.handleRuntime(conn, msg)
	case strings.HasPrefix(method, "Input."):
		result, cdpErr = b.handleInput(conn, msg)
	case strings.HasPrefix(method, "Network."):
		result, cdpErr = b.handleNetwork(conn, msg)
	case strings.HasPrefix(method, "Emulation."):
		result, cdpErr = b.handleEmulation(conn, msg)
	case strings.HasPrefix(method, "DOM."):
		result, cdpErr = b.handleDOM(conn, msg)
	case strings.HasPrefix(method, "Accessibility."):
		result, cdpErr = b.handleAccessibility(conn, msg)
	case strings.HasPrefix(method, "Console."):
		result, cdpErr = b.handleConsole(conn, msg)
	case strings.HasPrefix(method, "Fetch."):
		result, cdpErr = b.handleFetch(conn, msg)
	case strings.HasPrefix(method, "Performance."):
		result, cdpErr = b.handlePerformance(conn, msg)
	case strings.HasPrefix(method, "IO."):
		result, cdpErr = b.handleIO(conn, msg)
	case strings.HasPrefix(method, "Tracing."):
		result, cdpErr = b.handleTracing(conn, msg)
	case strings.HasPrefix(method, "CSS."):
		result, cdpErr = b.handleCSS(conn, msg)
	case strings.HasPrefix(method, "DOMStorage."):
		result, cdpErr = b.handleDOMStorage(conn, msg)
	default:
		result, cdpErr = b.handleStub(conn, msg)
	}

	resp := &cdp.Message{
		ID:        msg.ID,
		SessionID: msg.SessionID,
	}
	if cdpErr != nil {
		resp.Error = cdpErr
	} else {
		if result == nil {
			result = json.RawMessage(`{}`)
		}
		resp.Result = result
	}

	if err := conn.Send(resp); err != nil {
		log.Printf("failed to send CDP response for %s: %v", method, err)
	}
}

// resolveSession maps a CDP sessionID to a Juggler sessionID.
func (b *Bridge) resolveSession(cdpSessionID string) string {
	if cdpSessionID == "" {
		return ""
	}
	if info, ok := b.sessions.Get(cdpSessionID); ok {
		return info.JugglerSessionID
	}
	return cdpSessionID
}

// callJuggler is a convenience wrapper for backend.Call with session resolution.
func (b *Bridge) callJuggler(cdpSessionID, method string, params interface{}) (json.RawMessage, error) {
	sessionID := b.resolveSession(cdpSessionID)
	var raw json.RawMessage
	if params != nil {
		var err error
		raw, err = json.Marshal(params)
		if err != nil {
			return nil, err
		}
	}
	return b.backend.Call(sessionID, method, raw)
}

// nextCtxID allocates a new unique execution context ID.
func (b *Bridge) nextCtxID() int {
	b.ctxMapMu.Lock()
	b.ctxCounter++
	id := b.ctxCounter
	b.ctxMapMu.Unlock()
	return id
}

// isolatedWorldInfo tracks an isolated world for re-emission after navigation.
type isolatedWorldInfo struct {
	WorldName string
	FrameID   string
}

// latestContextForSession returns the most recent Juggler execution context for a CDP session.
func (b *Bridge) latestContextForSession(cdpSessionID string) string {
	jugglerSessionID := b.resolveSession(cdpSessionID)
	b.latestCtxMu.RLock()
	defer b.latestCtxMu.RUnlock()
	return b.latestCtx[jugglerSessionID]
}

func (b *Bridge) cdpFrameIDForSession(cdpSessionID, frameID string) string {
	if frameID == "" {
		return frameID
	}
	info, ok := b.sessions.Get(cdpSessionID)
	if !ok {
		return frameID
	}
	return b.cdpFrameIDForInfo(info, frameID)
}

func (b *Bridge) cdpFrameIDForJugglerSession(jugglerSessionID, frameID string) string {
	if frameID == "" {
		return frameID
	}
	if info, ok := b.sessions.GetByJugglerSession(jugglerSessionID); ok {
		return b.cdpFrameIDForInfo(info, frameID)
	}
	b.autoAttach.mu.Lock()
	pair, ok := b.autoAttach.pairs[jugglerSessionID]
	b.autoAttach.mu.Unlock()
	if ok {
		if info, ok := b.sessions.Get(pair.pageSessionID); ok {
			return b.cdpFrameIDForInfo(info, frameID)
		}
	}
	return frameID
}

func (b *Bridge) cdpFrameIDForInfo(info *cdp.SessionInfo, frameID string) string {
	if info == nil || frameID == "" {
		return frameID
	}
	if info.Type == "page" && info.FrameID != "" && info.TargetID != "" && frameID == info.FrameID {
		return info.TargetID
	}
	return frameID
}

func (b *Bridge) jugglerFrameIDForSession(cdpSessionID, frameID string) string {
	if frameID == "" {
		return frameID
	}
	info, ok := b.sessions.Get(cdpSessionID)
	if !ok {
		return frameID
	}
	if info.Type != "page" || info.FrameID == "" {
		return frameID
	}
	if frameID == info.TargetID || frameID == "main" {
		return info.FrameID
	}
	// The client may be holding a frame id that no longer exists (the tab was
	// replaced, or the page navigated while a command was in flight). Chrome
	// resolves a stale frame id to the live one instead of failing the whole
	// command with "no such frame"; do the same. Only the main frame is
	// tracked per session, so this deliberately redirects unknown frame ids
	// (typically stale ones) to it.
	return info.FrameID
}

// emitEvent sends a CDP event to all connected clients.
func (b *Bridge) emitEvent(method string, params interface{}, sessionID string) {
	var raw json.RawMessage
	if params != nil {
		raw, _ = json.Marshal(params)
	}
	b.server.Broadcast(&cdp.Message{
		Method:    method,
		Params:    raw,
		SessionID: sessionID,
	})
}
