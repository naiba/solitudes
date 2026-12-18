package activitypub

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	if parameters.KeyID != "https://remote.example/users/alice#main-key" {
		t.Fatalf("key id %q", parameters.KeyID)
	}
	if err := Verify(request, body, parameters, publicPEM); err != nil {
		t.Fatalf("a correctly signed request was rejected: %v", err)
	}
	if err := Verify(request, []byte(`{"type":"Delete"}`), parameters, publicPEM); err == nil || err.Error() != "body digest does not match" {
		t.Fatal("a changed body was accepted")
	}
	otherPublic, _, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if Verify(request, body, parameters, otherPublic) != rsa.ErrVerification {
		t.Fatal("another key verified the signature")
	}
	moved := request.Clone(request.Context())
	moved.URL.Path = "/ap/users/someone/inbox"
	if Verify(moved, body, parameters, publicPEM) != rsa.ErrVerification {
		t.Fatal("a signature for one path was accepted on another")
	}
	rehosted := request.Clone(request.Context())
	rehosted.Host = "other.example"
	if Verify(rehosted, body, parameters, publicPEM) != rsa.ErrVerification {
		t.Fatal("a signature for one host was accepted on another")
	}
}

func TestVerifyRequiresTheProtectiveHeaders(t *testing.T) {
	publicPEM, privatePEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{}`)
	// Sign the incomplete headers themselves, so RSA verification alone would succeed.
	for missing, reason := range map[string]string{"(request-target)": "signature does not cover (request-target)", "host": "signature does not cover host", "date": "signature covers neither date nor (created)", "digest": "signature does not cover the body digest"} {
		weak := signedPost(t, "https://blog.example/inbox", body, privatePEM)
		var headers []string
		for _, header := range []string{"(request-target)", "host", "date", "digest"} {
			if header != missing {
				headers = append(headers, header)
			}
		}
		signedWith(t, weak, privatePEM, headers, "", "")
		params, err := ParseSignature(weak)
		if err != nil {
			t.Fatal(err)
		}
		if err := Verify(weak, body, params, publicPEM); err == nil || err.Error() != reason {
			t.Errorf("missing %s: %v, want %s", missing, err, reason)
		}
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

// signedWith signs request as a server choosing its own signature may:
// over headers, with (created) and (expires) given as created and
// expires ("" leaves one out of the header).
func signedWith(t *testing.T, request *http.Request, privatePEM string, headers []string, created, expires string) *http.Request {
	t.Helper()
	parameters := &SignatureParameters{Headers: headers, Created: created, Expires: expires}
	key, err := parsePrivateKey(privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	hashed := sha256.Sum256([]byte(buildSigningString(request, parameters.Headers, parameters)))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		t.Fatal(err)
	}
	header := `keyId="https://remote.example/users/alice#main-key",algorithm="hs2019"`
	if created != "" {
		header += ",created=" + created
	}
	if expires != "" {
		header += ",expires=" + expires
	}
	request.Header.Set("Signature", header+fmt.Sprintf(`,headers="%s",signature="%s"`, strings.Join(headers, " "), base64.StdEncoding.EncodeToString(signature)))
	return request
}

func unixSeconds(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }

// A signature is good from its signing time ((created) when signed, a
// signed Date otherwise) until its signed (expires), or five minutes
// after it was made, never longer than twelve hours, with an hour either
// side for clocks that differ (Mastodon's window). A Digest header may
// list several digests, the algorithm in any case. A signature giving
// its time as (created), as hs2019 allows, or as a decimal, was refused.
func TestVerifyChecksTheSigningTimeAndDigest(t *testing.T) {
	publicPEM, privatePEM, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"type":"Create"}`)
	sum := sha256.Sum256(body)
	good := "SHA-256=" + base64.StdEncoding.EncodeToString(sum[:])
	now := time.Now()
	withCreated := []string{"(request-target)", "host", "(created)", "(expires)", "digest"}
	withDate := []string{"(request-target)", "host", "date", "digest"}
	for _, check := range []struct {
		name             string
		headers          []string
		created, expires string
		date             time.Time
		digest           string
		rejection        string
	}{
		{"made now", withCreated, unixSeconds(now), unixSeconds(now.Add(5 * time.Minute)), time.Time{}, good, ""},
		{"a digest list", withCreated, unixSeconds(now), unixSeconds(now.Add(5 * time.Minute)), time.Time{}, "sha-256=" + strings.TrimPrefix(good, "SHA-256=") + ", SHA-512=b3RoZXI=", ""},
		{"a digest list without the body's", withCreated, unixSeconds(now), unixSeconds(now.Add(5 * time.Minute)), time.Time{}, "SHA-256=d3Jvbmc=, SHA-512=" + strings.TrimPrefix(good, "SHA-256="), "body digest does not match"},
		{"a digest without SHA-256", withCreated, unixSeconds(now), unixSeconds(now.Add(5 * time.Minute)), time.Time{}, "SHA-512=" + strings.TrimPrefix(good, "SHA-256="), "body digest does not match"},
		{"decimal times", withCreated, fmt.Sprintf("%d.25", now.Unix()), fmt.Sprintf("%d.75", now.Add(5*time.Minute).Unix()), time.Time{}, good, ""},
		{"made long ago with a long expiry", withCreated, unixSeconds(now.Add(-14 * time.Hour)), unixSeconds(now.Add(time.Hour)), time.Time{}, good, "signature has expired"},
		{"expired", withCreated, unixSeconds(now.Add(-3 * time.Hour)), unixSeconds(now.Add(-2 * time.Hour)), time.Time{}, good, "signature has expired"},
		{"expired within the clock margin", withCreated, unixSeconds(now.Add(-40 * time.Minute)), unixSeconds(now.Add(-30 * time.Minute)), time.Time{}, good, ""},
		{"made later within the clock margin", withCreated, unixSeconds(now.Add(30 * time.Minute)), unixSeconds(now.Add(35 * time.Minute)), time.Time{}, good, ""},
		{"made in the future", withCreated, unixSeconds(now.Add(2 * time.Hour)), unixSeconds(now.Add(2*time.Hour + 5*time.Minute)), time.Time{}, good, "signature is dated in the future"},
		{"(created) signed without being given", withCreated, "", unixSeconds(now.Add(5 * time.Minute)), time.Time{}, good, "signature (created): signed without being given"},
		{"(created) malformed", withCreated, "soon", unixSeconds(now.Add(5 * time.Minute)), time.Time{}, good, "signature (created): malformed"},
		{"(created) with a stale Date beside it", withCreated, unixSeconds(now), unixSeconds(now.Add(5 * time.Minute)), now.Add(-48 * time.Hour), good, ""},
		{"inverted", withCreated, unixSeconds(now), unixSeconds(now.Add(-time.Second)), time.Time{}, good, "signature expires before creation"},
		{"(created) without (expires), recent", []string{"(request-target)", "host", "(created)", "digest"}, unixSeconds(now.Add(-30 * time.Minute)), "", time.Time{}, good, ""},
		{"(created) without (expires), two hours old", []string{"(request-target)", "host", "(created)", "digest"}, unixSeconds(now.Add(-2 * time.Hour)), "", time.Time{}, good, "signature has expired"},
		{"a Date made now", withDate, "", "", now, good, ""},
		{"a Date with an unsigned malformed created", withDate, "soon", "", now, good, ""},
		{"a Date two hours old", withDate, "", "", now.Add(-2 * time.Hour), good, "signature has expired"},
		{"a Date thirteen hours old", withDate, "", "", now.Add(-13 * time.Hour), good, "signature has expired"},
		{"no time signed", []string{"(request-target)", "host", "digest"}, "", "", now, good, "signature covers neither date nor (created)"},
	} {
		request := httptest.NewRequest(http.MethodPost, "https://blog.example/inbox", bytes.NewReader(body))
		request.Header.Set("Digest", check.digest)
		if !check.date.IsZero() {
			request.Header.Set("Date", check.date.UTC().Format(http.TimeFormat))
		}
		signedWith(t, request, privatePEM, check.headers, check.created, check.expires)
		parameters, err := ParseSignature(request)
		if err != nil {
			t.Fatalf("%s: %v", check.name, err)
		}
		err = Verify(request, body, parameters, publicPEM)
		if (err == nil) != (check.rejection == "") || err != nil && err.Error() != check.rejection {
			t.Errorf("%s: %v, expected rejection %q", check.name, err, check.rejection)
		}
	}
}

func TestSignedRequestTargetOnWire(t *testing.T) {
	pub, priv, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, err := ParseSignature(r)
		if err == nil {
			err = Verify(r, nil, p, pub)
		}
		if err != nil {
			t.Errorf("%q: %v", r.RequestURI, err)
		}
	}))
	defer srv.Close()
	for _, suffix := range []string{"", "/inbox?"} {
		req, err := http.NewRequest("POST", srv.URL+suffix, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := Sign(req, nil, "https://example.com/key", priv); err != nil {
			t.Fatal(err)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
}
func TestNamedObjectDeliveryKey(t *testing.T) {
	a := Object{"type": "Undo", "object": Object{"type": "Like", "object": Object{"id": "post"}}}
	data, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	var b Object
	if err = json.Unmarshal(data, &b); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []Object{a, b} {
		if k, id := DeliveryKey(obj); k != "Undo Like" || id != "post" || obj.Embedded("object").Type() != "Like" {
			t.Errorf("%s %s", k, id)
		}
	}
}
