package main

import "testing"

func TestFetchBlocksNonPublic(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:11434/api/tags", "http://localhost:11434/", "http://192.168.1.1/", "http://169.254.169.254/", "file:///etc/passwd"} {
		if _, _, err := fetch(u, acceptHTML); err == nil {
			t.Errorf("%s: expected error", u)
		} else {
			t.Logf("%s: %v", u, err)
		}
	}
	if _, _, err := fetch("https://reform.news/be/feed/", acceptXML); err != nil {
		t.Errorf("public feed blocked: %v", err)
	}
}
