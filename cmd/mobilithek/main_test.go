package main

import "testing"

func TestRedactURL(t *testing.T) {
	got := redactURL("https://user:pw@example.org/api/push?token=secret&x=1")
	if got != "https://***@example.org/api/push?token=***&x=***" {
		t.Fatal(got)
	}
}
