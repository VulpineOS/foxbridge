package bridge

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/VulpineOS/foxbridge/pkg/cdp"
)

func (b *Bridge) handleNetwork(conn *cdp.Connection, msg *cdp.Message) (json.RawMessage, *cdp.Error) {
	switch msg.Method {
	case "Network.enable", "Network.disable":
		// Juggler auto-enables network events; no-op.
		return json.RawMessage(`{}`), nil

	case "Network.setCacheDisabled":
		return json.RawMessage(`{}`), nil

	case "Network.setCookies":
		var params struct {
			Cookies []json.RawMessage `json:"cookies"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil, &cdp.Error{Code: -32602, Message: "invalid params"}
		}

		jugglerParams := map[string]interface{}{
			"cookies": params.Cookies,
		}

		// Include browserContextId if we have a session with one.
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}

		_, err := b.callJuggler("", "Browser.setCookies", jugglerParams)
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return json.RawMessage(`{}`), nil

	case "Network.getAllCookies":
		// agent-browser state save/read uses this to capture every cookie.
		// BiDi exposes cookies through Browser.getCookies without a URL filter.
		result, err := b.callJuggler("", "Browser.getCookies", map[string]interface{}{})
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return result, nil

	case "Network.getCookies":
		var params struct {
			URLs []string `json:"urls"`
		}
		if msg.Params != nil {
			json.Unmarshal(msg.Params, &params)
		}

		// Juggler's getCookies only accepts browserContextId — no URLs filter
		jugglerParams := map[string]interface{}{}
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}

		result, err := b.callJuggler("", "Browser.getCookies", jugglerParams)
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return result, nil

	case "Network.deleteCookies":
		// Puppeteer uses this to delete specific cookies
		// Map to clearBrowserCookies as fallback (clears all for context)
		jugglerParams := map[string]interface{}{}
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}
		b.callJuggler("", "Browser.clearCookies", jugglerParams)
		return json.RawMessage(`{}`), nil

	case "Network.clearBrowserCookies":
		jugglerParams := map[string]interface{}{}
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}

		_, err := b.callJuggler("", "Browser.clearCookies", jugglerParams)
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return json.RawMessage(`{}`), nil

	case "Network.setExtraHTTPHeaders":
		var params struct {
			Headers map[string]string `json:"headers"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil, &cdp.Error{Code: -32602, Message: "invalid params"}
		}

		jugglerParams := map[string]interface{}{
			"headers": params.Headers,
		}
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}

		_, err := b.callJuggler("", "Browser.setExtraHTTPHeaders", jugglerParams)
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return json.RawMessage(`{}`), nil

	case "Network.setRequestInterception":
		var params struct {
			Patterns []json.RawMessage `json:"patterns"`
		}
		if msg.Params != nil {
			json.Unmarshal(msg.Params, &params)
		}

		jugglerParams := map[string]interface{}{
			"enabled": len(params.Patterns) > 0,
		}
		if msg.SessionID != "" {
			if info, ok := b.sessions.Get(msg.SessionID); ok {
				b.setJugglerBrowserContext(jugglerParams, info.BrowserContextID)
			}
		}

		_, err := b.callJuggler("", "Browser.setRequestInterception", jugglerParams)
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		return json.RawMessage(`{}`), nil

	case "Network.setUserAgentOverride":
		var params struct {
			UserAgent string `json:"userAgent"`
		}
		if msg.Params != nil {
			json.Unmarshal(msg.Params, &params)
		}
		if params.UserAgent != "" {
			jugglerUA := map[string]interface{}{
				"userAgent": params.UserAgent,
			}
			if msg.SessionID != "" {
				if info, ok := b.sessions.Get(msg.SessionID); ok {
					b.setJugglerBrowserContext(jugglerUA, info.BrowserContextID)
				}
			}
			b.callJuggler("", "Browser.setUserAgentOverride", jugglerUA)
		}
		return json.RawMessage(`{}`), nil

	case "Network.emulateNetworkConditions":
		// Juggler doesn't support network throttling directly.
		// No-op but return success so Puppeteer doesn't error.
		return json.RawMessage(`{}`), nil

	case "Network.getResponseBody":
		var params struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			return nil, &cdp.Error{Code: -32602, Message: "invalid params"}
		}

		// WebDriver BiDi exposes network events but no response body, and
		// Firefox has no Browser.getResponseBody. Re-fetch only safe GETs;
		// replaying a write here would be a side effect. This gives flow
		// capture the first-party JSON body it needs for flow save/run.
		b.requestMetaMu.RLock()
		meta, known := b.requestMeta[params.RequestID]
		b.requestMetaMu.RUnlock()
		if !known || meta.Method != "GET" || !strings.HasPrefix(meta.URL, "http") {
			return marshalResult(map[string]interface{}{"body": "", "base64Encoded": false})
		}
		expr := fmt.Sprintf(`(async function(){
			try {
				var r = await fetch(%s, {credentials:'include'});
				return await r.text();
			} catch (e) { return ''; }
		})()`, strconv.Quote(meta.URL))
		result, err := b.callJuggler(msg.SessionID, "Runtime.evaluate", map[string]interface{}{
			"expression":    expr,
			"awaitPromise":  true,
			"returnByValue": true,
		})
		if err != nil {
			return marshalResult(map[string]interface{}{"body": "", "base64Encoded": false})
		}
		var evaluated struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if err := json.Unmarshal(result, &evaluated); err != nil || evaluated.Result.Value == "" {
			return marshalResult(map[string]interface{}{"body": "", "base64Encoded": false})
		}
		return marshalResult(map[string]interface{}{"body": evaluated.Result.Value, "base64Encoded": false})

	default:
		return nil, &cdp.Error{Code: -32601, Message: fmt.Sprintf("method not found: %s", msg.Method)}
	}
}
