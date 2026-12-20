package paths

import "testing"

func TestNorm(t *testing.T) {
	cases := map[string]string{
		"":           "",
		"  Photos  ": "Photos",
		"a/b/":       "a/b",
		"./a//b":     "a/b",
		"a\\b":       "a/b",
	}
	for in, want := range cases {
		got, err := Norm(in)
		if err != nil {
			t.Fatalf("Norm(%q) error: %v", in, err)
		}
		if got != want {
			t.Fatalf("Norm(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := Norm("a/../b"); err == nil {
		t.Fatal("expected error for ..")
	}
}

func TestCoversAndDepth(t *testing.T) {
	if !Covers("", "anything/x") {
		t.Fatal("empty prefix must cover all")
	}
	if !Covers("a", "a") || !Covers("a", "a/b") {
		t.Fatal("prefix coverage broken")
	}
	if Covers("a", "ab") {
		t.Fatal("prefix must not match sibling")
	}
	if Depth("") != 0 || Depth("a") != 1 || Depth("a/b") != 2 {
		t.Fatal("depth broken")
	}
}

func TestInScope(t *testing.T) {
	include := []string{""}
	exclude := []string{"Private"}
	if !InScope("Photos/a.jpg", include, exclude) {
		t.Fatal("should be in scope")
	}
	if InScope("Private/a.jpg", include, exclude) {
		t.Fatal("excluded path must be out of scope")
	}
	// deeper exclude wins over shallower include
	inc2 := []string{"", "Photos"}
	exc2 := []string{"Photos/Private"}
	if InScope("Photos/Private/a.jpg", inc2, exc2) {
		t.Fatal("deeper exclude must win")
	}
	if !InScope("Photos/Public/a.jpg", inc2, exc2) {
		t.Fatal("sibling of exclude must be in scope")
	}
	// equal depth: exclude wins
	inc3 := []string{"Photos"}
	exc3 := []string{"Photos"}
	if InScope("Photos/a.jpg", inc3, exc3) {
		t.Fatal("equal depth exclude must win")
	}
	// not included at all
	if InScope("Other/a.jpg", []string{"Photos"}, nil) {
		t.Fatal("must be out of scope when include does not cover")
	}
}

func TestMinimal(t *testing.T) {
	got := Minimal([]string{"", "Photos", "Photos/Sub"})
	if len(got) != 1 || got[0] != "" {
		t.Fatalf("minimal = %v", got)
	}
	got2 := Minimal([]string{"b", "a", "a/c"})
	if len(got2) != 2 || got2[0] != "a" || got2[1] != "b" {
		t.Fatalf("minimal2 = %v", got2)
	}
}

func TestToggleAndState(t *testing.T) {
	inc, exc := Toggle(nil, nil, "Photos", true)
	if len(inc) != 1 || inc[0] != "Photos" {
		t.Fatalf("inc = %v", inc)
	}
	if State("Photos", inc, exc) != "on" {
		t.Fatal("state should be on")
	}
	inc2, exc2 := Toggle(inc, exc, "Photos/Sub", false)
	if len(exc2) != 1 || exc2[0] != "Photos/Sub" {
		t.Fatalf("exc = %v", exc2)
	}
	if State("Photos", inc2, exc2) != "partial" {
		t.Fatal("parent must be partial")
	}
}
