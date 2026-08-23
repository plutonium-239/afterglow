package crushdb

import (
	"encoding/json"
	"strings"
)

// PartType enumerates the "type" values found inside a message's parts array.
type PartType string

const (
	PartText       PartType = "text"
	PartReasoning  PartType = "reasoning"
	PartToolCall   PartType = "tool_call"
	PartToolResult PartType = "tool_result"
	PartBinary     PartType = "binary"
	PartShell      PartType = "shell_command"
	PartFinish     PartType = "finish"
)

// FileTouch describes a file path encountered while walking message parts,
// classified by how the model interacted with it.
type FileTouch struct {
	Path string
	Kind string // "write" | "read"
}

// PartsExtract walks a message's parts JSON and returns:
//   - body: concatenation of user/assistant text and reasoning "thinking"
//   - touches: file paths derived from tool calls (write/edit/multiedit =
//     "write"; view/read/grep/ls/glob = "read") and binary attachments ("read")
//
// Tool results and shell output are intentionally skipped: they are large and
// noisy and would dominate the index without adding semantic signal.
func PartsExtract(partsJSON string) (body string, touches []FileTouch) {
	var parts []map[string]any
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return "", nil
	}

	var b strings.Builder
	for _, p := range parts {
		t, _ := p["type"].(string)
		data, _ := p["data"].(map[string]any)
		if data == nil {
			continue
		}
		switch PartType(t) {
		case PartText:
			if txt, ok := data["text"].(string); ok && txt != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(txt)
			}
		case PartReasoning:
			if th, ok := data["thinking"].(string); ok && th != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(th)
			}
		case PartToolCall:
			name, _ := data["name"].(string)
			input, _ := data["input"].(string)
			if path := pathFromToolCall(name, input); path != "" {
				kind := "read"
				if isWriteTool(name) {
					kind = "write"
				}
				touches = append(touches, FileTouch{Path: path, Kind: kind})
			}
		case PartBinary:
			if path, ok := data["Path"].(string); ok && path != "" {
				touches = append(touches, FileTouch{Path: path, Kind: "read"})
			}
		}
	}
	return b.String(), touches
}

var writeTools = map[string]struct{}{
	"write":              {},
	"edit":               {},
	"multiedit":          {},
	"lsp_replace_symbol": {},
	"lsp_rename":         {},
}

func isWriteTool(name string) bool {
	_, ok := writeTools[name]
	return ok
}

// pathFromToolCall parses a tool call's input blob and returns the referenced
// file_path if present. Inputs are JSON objects but some are prefixed with a
// leading space; tolerate that.
func pathFromToolCall(name, input string) string {
	input = strings.TrimSpace(input)
	if input == "" {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(input), &obj); err != nil {
		return ""
	}
	if p, ok := obj["file_path"].(string); ok && p != "" {
		return p
	}
	// multiedit/replace_symbol may key on different fields; fall back.
	for _, k := range []string{"path", "old_string_path", "new_path"} {
		if p, ok := obj[k].(string); ok && p != "" {
			return p
		}
	}
	return ""
}
