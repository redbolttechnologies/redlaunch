// Package mcprpc implements the parts of the Model Context Protocol that do not
// depend on the offered tools.
package mcprpc

import (
	"bytes"
	"encoding/json"
	"regexp"
)

const (
	// ProtocolVersion is the newest supported protocol version.
	ProtocolVersion = "2025-11-25"
	// MaxMessageBytes limits one message.
	MaxMessageBytes = 1 << 20
)

var integerID = regexp.MustCompile(`^-?[0-9]+$`)

// Request is a JSON-RPC message from the client.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

// Error is a JSON-RPC protocol error. It is sent to the client.
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Failure creates a protocol error.
func Failure(code int, message string) *Error { return &Error{Code: code, Message: message} }

// ValidID accepts string and integer IDs.
func ValidID(id json.RawMessage) bool {
	var value string
	return json.Unmarshal(id, &value) == nil && len(id) > 0 && id[0] == '"' || integerID.Match(id)
}

// Tool describes a tool to the client.
type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations map[string]any `json:"annotations"`
}

// Schema describes the arguments of a tool.
func Schema(properties map[string]any, required ...string) map[string]any {
	if required == nil {
		required = []string{}
	}
	return map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false}
}

// DecodeArguments strictly decodes the arguments of a tool call.
func DecodeArguments(raw json.RawMessage, target any) bool {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil
}

// ToolResult is the text answer of a tool call.
func ToolResult(content string, isError bool) any {
	return map[string]any{"content": []any{map[string]string{"type": "text", "text": content}}, "isError": isError}
}
