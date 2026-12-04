package mcpserver

import (
	"context"
	"testing"
)

func TestNormalizeRef(t *testing.T) {
	cases := map[string]string{
		"@e12":  "e12",
		"e12":   "e12",
		" @e3 ": "e3",
		"  ":    "",
		"":      "",
	}
	for in, want := range cases {
		if got := normalizeRef(in); got != want {
			t.Errorf("normalizeRef(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWaitForURLValidation(t *testing.T) {
	s := &Server{}
	_, _, err := s.handleWaitForURL(context.Background(), nil, WaitForURLInput{})
	if err == nil {
		t.Fatal("expected error when both contains and notContains are empty")
	}
}

func TestClickTextValidation(t *testing.T) {
	s := &Server{}
	_, _, err := s.handleClickText(context.Background(), nil, ClickTextInput{Query: "   "})
	if err == nil {
		t.Fatal("expected error when query is empty")
	}
	sid, tid, snapID, apiErr := s.resolveActionTarget(nil, "sess-1", "tab-1", "snap-1", true)
	if apiErr != nil || sid != "sess-1" || tid != "tab-1" || snapID != "snap-1" {
		t.Fatalf("unexpected resolveActionTarget(needSnapshot=true): (%q, %q, %q, %+v)", sid, tid, snapID, apiErr)
	}
	sid, tid, snapID, apiErr = s.resolveActionTarget(nil, "sess-1", "tab-1", "snap-1", false)
	if apiErr != nil || sid != "sess-1" || tid != "tab-1" || snapID != "" {
		t.Fatalf("unexpected resolveActionTarget(needSnapshot=false): (%q, %q, %q, %+v)", sid, tid, snapID, apiErr)
	}
}
