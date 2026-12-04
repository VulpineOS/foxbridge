package bridge

import (
	"encoding/json"

	"github.com/VulpineOS/foxbridge/pkg/cdp"
)

// handleTracing forwards Chrome's Tracing commands to the backend. The BiDi
// backend implements them by collecting protocol events, so agent-browser's
// trace and profiler commands produce a real trace file.
func (b *Bridge) handleTracing(conn *cdp.Connection, msg *cdp.Message) (json.RawMessage, *cdp.Error) {
	switch msg.Method {
	case "Tracing.start", "Tracing.end", "Tracing.recordClockSyncMarker":
		params := msg.Params
		if params == nil {
			params = json.RawMessage(`{}`)
		}
		result, err := b.callJuggler(msg.SessionID, msg.Method, rawToMap(params))
		if err != nil {
			return nil, &cdp.Error{Code: -32000, Message: err.Error()}
		}
		if result == nil {
			return json.RawMessage(`{}`), nil
		}
		return result, nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

// rawToMap converts a json.RawMessage into a map for callJuggler, which takes
// a map[string]interface{}.
func rawToMap(raw json.RawMessage) map[string]interface{} {
	m := map[string]interface{}{}
	if raw != nil {
		_ = json.Unmarshal(raw, &m)
	}
	return m
}
