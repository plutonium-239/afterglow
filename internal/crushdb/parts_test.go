package crushdb

import (
	"strings"
	"testing"
)

func TestPartsExtract(t *testing.T) {
	cases := []struct {
		name    string
		parts   string
		body    string
		touches []FileTouch
	}{
		{name: "not json", parts: "broken"},
		{name: "empty", parts: "[]"},
		{
			name: "text and reasoning",
			parts: `[{"type":"text","data":{"text":"first"}},
				{"type":"reasoning","data":{"thinking":"why"}},
				{"type":"text","data":{"text":"second"}}]`,
			body: "first\nwhy\nsecond",
		},
		{
			name: "tool calls",
			parts: `[{"type":"tool_call","data":{"name":"write","input":"{\"file_path\":\"a.go\"}"}},
				{"type":"tool_call","data":{"name":"view","input":"{\"file_path\":\"b.go\"}"}},
				{"type":"tool_call","data":{"name":"grep","input":" {\"path\":\"dir\"}"}},
				{"type":"tool_call","data":{"name":"bash","input":"{\"command\":\"ls\"}"}},
				{"type":"tool_call","data":{"name":"edit","input":"not json"}}]`,
			touches: []FileTouch{
				{Path: "a.go", Kind: "write"},
				{Path: "b.go", Kind: "read"},
				{Path: "dir", Kind: "read"},
			},
		},
		{
			name:    "binary attachment",
			parts:   `[{"type":"binary","data":{"Path":"image.png","MIMEType":"image/png","Data":"AAAA"}}]`,
			touches: []FileTouch{{Path: "image.png", Kind: "read"}},
		},
		{
			name:  "tool results and shell output are skipped",
			parts: `[{"type":"tool_result","data":{"output":"noise"}},{"type":"shell_command","data":{"command":"ls"}}]`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, touches := PartsExtract(c.parts)
			if body != c.body {
				t.Errorf("body is %q, want %q", body, c.body)
			}
			if strings.Join(pathsOf(touches), ",") != strings.Join(pathsOf(c.touches), ",") {
				t.Errorf("touches are %+v, want %+v", touches, c.touches)
			}
			for _, touch := range touches {
				if touch.Kind != "write" && touch.Kind != "read" {
					t.Errorf("touch %+v has kind %q, want write or read", touch, touch.Kind)
				}
			}
		})
	}
}

func pathsOf(touches []FileTouch) []string {
	out := make([]string, len(touches))
	for n, t := range touches {
		out[n] = t.Kind + ":" + t.Path
	}
	return out
}
