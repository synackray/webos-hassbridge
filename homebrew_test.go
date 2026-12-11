package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"1.3.1", "1.6.6", true}, {"1.0.11", "3.1.1", true}, {"0.8.0", "0.8.0", false},
		{"1.10.0", "1.9.9", false}, {"1.9.9", "1.10.0", true}, {"1.0", "1.0.1", true},
		{"1.0.1", "1.0", false}, {"v2.0.0", "2.0.1", true}, {"3.16.0", "3.15.9", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestRepoURLAllowed(t *testing.T) {
	for _, ok := range []string{"https://repo.webosbrew.org/api/apps.json", "http://127.0.0.1:8000/apps.json", "http://localhost/x"} {
		if !repoURLAllowed(ok) {
			t.Errorf("%s should be allowed", ok)
		}
	}
	for _, bad := range []string{"http://repo.webosbrew.org/api/apps.json", "file:///etc/passwd", "ftp://x/y", "", "https://"} {
		if repoURLAllowed(bad) {
			t.Errorf("%s should be refused", bad)
		}
	}
}

func TestFetchRepoFollowsPagesAndSkipsUnsafeEntries(t *testing.T) {
	hash := "ae4fa64f9e520b93a1dd76447328847a9bb09e04480f99eda27451ed9d138fbc"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/apps.json":
			fmt.Fprintf(w, `{"paging":{"nextUrl":"/page2.json"},"packages":[
			  {"id":"com.ok","title":"OK","manifest":{"id":"com.ok","version":"1.2.0","ipkUrl":"https://x/ok.ipk","ipkHash":{"sha256":"%s"}}},
			  {"id":"com.nohash","manifest":{"id":"com.nohash","version":"1","ipkUrl":"https://x/a.ipk","ipkHash":{"sha256":"zz"}}},
			  {"id":"com.http","manifest":{"id":"com.http","version":"1","ipkUrl":"http://evil/a.ipk","ipkHash":{"sha256":"%s"}}}]}`, hash, hash)
		case "/page2.json":
			fmt.Fprintf(w, `{"paging":{},"packages":[{"id":"com.two","manifest":{"id":"com.two","version":"2.0","ipkUrl":"https://x/two.ipk","ipkHash":{"sha256":"%s"}}}]}`, hash)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	pkgs, err := fetchRepo(context.Background(), srv.URL+"/apps.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) != 2 || pkgs["com.ok"].Version != "1.2.0" || pkgs["com.two"].Version != "2.0" {
		t.Fatalf("got %+v", pkgs)
	}
	if _, bad := pkgs["com.http"]; bad {
		t.Fatal("plain-http package download must be skipped")
	}
}
