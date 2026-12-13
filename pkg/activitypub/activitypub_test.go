package activitypub

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func signedPost(t *testing.T, target string, body []byte, privatePEM string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
	if err := Sign(request, body, "https://remote.example/users/alice#main-key", privatePEM); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestSignatureRoundTripAndTampering(t *testing.T) {
	publicPEM, privatePEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"Follow"}`)
	request := signedPost(t, "https://blog.example/inbox", body, privatePEM)
	parameters, err := ParseSignature(request)
	if err != nil {
		t.Fatal(err)
	}
	if parameters.KeyID != "https://remote.example/users/alice#main-key" || KeyOwner(parameters.KeyID) != "https://remote.example/users/alice" {
		t.Fatalf("key id %q", parameters.KeyID)
	}
	if err := Verify(request, body, parameters, publicPEM); err != nil {
		t.Fatalf("a correctly signed request was rejected: %v", err)
	}
	if Verify(request, []byte(`{"type":"Delete"}`), parameters, publicPEM) == nil {
		t.Fatal("a changed body was accepted")
	}
	otherPublic, _, _ := GenerateKey()
	if Verify(request, body, parameters, otherPublic) == nil {
		t.Fatal("another key verified the signature")
	}
	moved := request.Clone(request.Context())
	moved.URL.Path = "/ap/users/someone/inbox"
	if Verify(moved, body, parameters, publicPEM) == nil {
		t.Fatal("a signature for one path was accepted on another")
	}
	rehosted := request.Clone(request.Context())
	rehosted.Host = "other.example"
	if Verify(rehosted, body, parameters, publicPEM) == nil {
		t.Fatal("a signature for one host was accepted on another")
	}
}

func TestVerifyRequiresTheProtectiveHeaders(t *testing.T) {
	publicPEM, privatePEM, _ := GenerateKey()
	body := []byte(`{}`)
	stale := signedPost(t, "https://blog.example/inbox", body, privatePEM)
	stale.Header.Set("Date", time.Now().Add(-13*time.Hour).UTC().Format(http.TimeFormat))
	if parameters, _ := ParseSignature(stale); Verify(stale, body, parameters, publicPEM) == nil {
		t.Fatal("an old request was accepted")
	}
	weak := signedPost(t, "https://blog.example/inbox", body, privatePEM)
	weak.Header.Set("Signature", strings.Replace(weak.Header.Get("Signature"), "headers=\"(request-target) host date digest\"", "headers=\"date\"", 1))
	if parameters, _ := ParseSignature(weak); parameters != nil && Verify(weak, body, parameters, publicPEM) == nil {
		t.Fatal("a signature over the date alone was accepted")
	}
	if _, err := ParseSignature(httptest.NewRequest(http.MethodPost, "https://blog.example/inbox", nil)); err == nil {
		t.Fatal("an unsigned request parsed")
	}
}

func TestObjectHelpersReadEveryShape(t *testing.T) {
	object := Object{"type": []any{"Note"}, "to": PublicAudience, "cc": []any{map[string]any{"id": "https://x.example/followers"}},
		"actor": map[string]any{"id": "https://x.example/users/a"}}
	if object.Type() != "Note" || !object.IsPublic() || ID(object["actor"]) != "https://x.example/users/a" {
		t.Fatalf("type %q public %v actor %q", object.Type(), object.IsPublic(), ID(object["actor"]))
	}
	if (Object{"to": []any{"https://x.example/users/b"}}).IsPublic() {
		t.Fatal("a direct message was taken as public")
	}
	text := HTMLToText(`<p>Hello <a href="https://x.example/@b">@b</a></p><p>Line<br>two</p><script>alert(1)</script>`, 100)
	if text != "Hello @b\n\nLine\ntwo" {
		t.Fatalf("text %q", text)
	}
	if got := HTMLToText("<p>"+strings.Repeat("a", 50)+"</p>", 10); len([]rune(got)) != 10 || !strings.HasSuffix(got, "…") {
		t.Fatalf("clipped %q", got)
	}
}
