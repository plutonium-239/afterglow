package main

import "testing"

func TestParseArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		want    string
		deleted bool
	}{
		{name: "none", want: defaultDBPath},
		{name: "path", args: []string{"a/crush.db"}, want: "a/crush.db"},
		{name: "flag", args: []string{"--show-deleted"}, want: defaultDBPath, deleted: true},
		{name: "flag after path", args: []string{"a/crush.db", "--show-deleted"}, want: "a/crush.db", deleted: true},
		{name: "flag before path", args: []string{"--show-deleted", "a/crush.db"}, want: "a/crush.db", deleted: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, deleted := parseArgs(c.args)
			if got != c.want || deleted != c.deleted {
				t.Errorf("parseArgs(%q) gave %q, %v; want %q, %v", c.args, got, deleted, c.want, c.deleted)
			}
		})
	}
}
