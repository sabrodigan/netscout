package main

import (
	"net/url"
	"testing"
)

func TestListWindow(t *testing.T) {
	skip, limit, err := listWindow(url.Values{})
	if err != nil || skip != 0 || limit != defaultListLimit {
		t.Fatalf("default window = %d,%d,%v", skip, limit, err)
	}

	skip, limit, err = listWindow(url.Values{"limit": {"3"}, "skip": {"50"}})
	if err != nil || skip != 50 || limit != 3 {
		t.Fatalf("explicit window = %d,%d,%v", skip, limit, err)
	}

	if _, _, err = listWindow(url.Values{"limit": {"0"}}); err == nil {
		t.Fatal("limit 0 was accepted")
	}
	if _, _, err = listWindow(url.Values{"limit": {"201"}}); err == nil {
		t.Fatal("limit above the cap was accepted")
	}
	if _, _, err = listWindow(url.Values{"skip": {"-1"}}); err == nil {
		t.Fatal("negative skip was accepted")
	}
	if _, _, err = listWindow(url.Values{"limit": {"nope"}}); err == nil {
		t.Fatal("non-numeric limit was accepted")
	}
}
