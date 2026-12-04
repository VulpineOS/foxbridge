package bidi

import (
	"encoding/json"
	"fmt"
)

// Message represents a WebDriver BiDi protocol message.
// Unlike Juggler, BiDi has no sessionId field — context is embedded in params.
// Requests have ID+Method+Params, responses have ID+Result/Error,
// events have Method+Params (no ID).
type Message struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *Error          `json:"error,omitempty"`
	// Message is the error detail of an error frame. BiDi puts it next to
	// the "error" code rather than inside it, so it has to be merged in
	// separately - without it the only thing left to report is the terse
	// code ("unknown error").
	Message string `json:"message,omitempty"`
}

// Error represents a WebDriver BiDi protocol error.
//
// BiDi error responses look like:
//	{"type":"error","id":3,"error":"invalid argument","message":"...","stacktrace":"..."}
// The "error" member is a STRING (the error code), not an object. Some
// producers use the CDP-ish object form, so both are accepted. Parsing an
// unknown error shape must never fail: a hard unmarshal error here used to
// tear down the entire BiDi connection on the first rejected command.
type Error struct {
	Code       string `json:"error"`
	Message    string `json:"message"`
	Stacktrace string `json:"stacktrace,omitempty"`
}

// UnmarshalJSON accepts either the BiDi string form or an object form.
func (e *Error) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		e.Code = s
		return nil
	}
	var obj struct {
		Code       json.RawMessage `json:"code"`
		Error      json.RawMessage `json:"error"`
		Message    string          `json:"message"`
		Stacktrace string          `json:"stacktrace"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return err
	}
	// BiDi names the error code "error"; CDP names it "code".
	code := obj.Error
	if len(code) == 0 {
		code = obj.Code
	}
	if len(code) > 0 {
		var num int
		if json.Unmarshal(code, &num) == nil {
			e.Code = fmt.Sprintf("%d", num)
		} else {
			_ = json.Unmarshal(code, &e.Code)
		}
	}
	e.Message = obj.Message
	e.Stacktrace = obj.Stacktrace
	return nil
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Code
}

// IsEvent returns true if this message is an event (no ID, has method).
func (m *Message) IsEvent() bool { return m.ID == 0 && m.Method != "" }

// IsResponse returns true if this message is a response (has ID, no method).
func (m *Message) IsResponse() bool { return m.ID != 0 && m.Method == "" }
