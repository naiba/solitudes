// Package activitypub implements the parts of ActivityPub that are protocol
// rather than site policy: HTTP Signatures (draft-cavage-http-signatures-12,
// as used by Mastodon), key handling and the JSON shapes of activities.
package activitypub

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ContentType is the media type of ActivityPub documents.
const ContentType = "application/activity+json"

// PublicAudience addresses an activity to everyone.
const PublicAudience = "https://www.w3.org/ns/activitystreams#Public"

// MaxClockSkew bounds how old or new a signed request may be.
const MaxClockSkew = 12 * time.Hour

// GenerateKey returns a new 2048-bit RSA key pair in PEM form.
func GenerateKey() (publicPEM, privatePEM string, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", "", err
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return "", "", err
	}
	publicPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public}))
	privatePEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	return publicPEM, privatePEM, nil
}

func parsePrivateKey(privatePEM string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(privatePEM))
	if block == nil {
		return nil, errors.New("invalid private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return key, nil
}

// ParsePublicKey reads a PEM public key in PKIX or PKCS#1 form.
func ParsePublicKey(publicPEM string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(publicPEM))
	if block == nil {
		return nil, errors.New("invalid public key")
	}
	if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if key, ok := parsed.(*rsa.PublicKey); ok {
			return key, nil
		}
		return nil, errors.New("public key is not RSA")
	}
	return x509.ParsePKCS1PublicKey(block.Bytes)
}

// Digest returns the Digest header value for a request body.
func Digest(body []byte) string {
	sum := sha256.Sum256(body)
	return "SHA-256=" + base64.StdEncoding.EncodeToString(sum[:])
}

// Sign adds Date, Digest (for requests with a body) and Signature headers.
// The signed headers are those Mastodon requires: (request-target), host,
// date and, with a body, digest.
func Sign(request *http.Request, body []byte, keyID, privatePEM string) error {
	key, err := parsePrivateKey(privatePEM)
	if err != nil {
		return err
	}
	request.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	request.Host = request.URL.Host
	headers := []string{"(request-target)", "host", "date"}
	if body != nil {
		request.Header.Set("Digest", Digest(body))
		headers = append(headers, "digest")
	}
	hashed := sha256.Sum256([]byte(buildSigningString(request, headers)))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hashed[:])
	if err != nil {
		return err
	}
	request.Header.Set("Signature", fmt.Sprintf("keyId=\"%s\",algorithm=\"rsa-sha256\",headers=\"%s\",signature=\"%s\"",
		keyID, strings.Join(headers, " "), base64.StdEncoding.EncodeToString(signature)))
	return nil
}

// SignatureParameters are the fields of a Signature header.
type SignatureParameters struct {
	KeyID     string
	Headers   []string
	Signature []byte
}

// ParseSignature reads the Signature header of a request.
func ParseSignature(request *http.Request) (*SignatureParameters, error) {
	header := request.Header.Get("Signature")
	if header == "" {
		return nil, errors.New("request is not signed")
	}
	values := map[string]string{}
	for _, part := range splitParameters(header) {
		name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		values[strings.ToLower(name)] = strings.Trim(value, "\"")
	}
	signature, err := base64.StdEncoding.DecodeString(values["signature"])
	if err != nil || values["keyid"] == "" || len(signature) == 0 {
		return nil, errors.New("malformed signature header")
	}
	if algorithm := values["algorithm"]; algorithm != "" && algorithm != "rsa-sha256" && algorithm != "hs2019" {
		return nil, fmt.Errorf("unsupported signature algorithm %q", algorithm)
	}
	headers := strings.Fields(strings.ToLower(values["headers"]))
	if len(headers) == 0 {
		headers = []string{"date"}
	}
	return &SignatureParameters{KeyID: values["keyid"], Headers: headers, Signature: signature}, nil
}

// Verify checks a signed request against the signer's public key. It
// requires (request-target), host and date to be signed so a signature
// cannot be replayed against another path or host, a fresh Date, and, for
// a body, a signed Digest that matches it.
func Verify(request *http.Request, body []byte, parameters *SignatureParameters, publicPEM string) error {
	key, err := ParsePublicKey(publicPEM)
	if err != nil {
		return err
	}
	signed := map[string]bool{}
	for _, header := range parameters.Headers {
		signed[header] = true
	}
	for _, required := range []string{"(request-target)", "host", "date"} {
		if !signed[required] {
			return fmt.Errorf("signature does not cover %s", required)
		}
	}
	date, err := http.ParseTime(request.Header.Get("Date"))
	if err != nil {
		return errors.New("missing or invalid Date header")
	}
	if skew := time.Since(date); skew > MaxClockSkew || skew < -MaxClockSkew {
		return errors.New("signature date is outside the allowed window")
	}
	if body != nil {
		if !signed["digest"] {
			return errors.New("signature does not cover the body digest")
		}
		if request.Header.Get("Digest") != Digest(body) {
			return errors.New("body digest does not match")
		}
	}
	hashed := sha256.Sum256([]byte(buildSigningString(request, parameters.Headers)))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, hashed[:], parameters.Signature)
}

func buildSigningString(request *http.Request, headers []string) string {
	var buffer bytes.Buffer
	for index, header := range headers {
		if index > 0 {
			buffer.WriteByte('\n')
		}
		switch header {
		case "(request-target)":
			target := request.URL.EscapedPath()
			if request.URL.RawQuery != "" {
				target += "?" + request.URL.RawQuery
			}
			fmt.Fprintf(&buffer, "(request-target): %s %s", strings.ToLower(request.Method), target)
		case "host":
			host := request.Host
			if host == "" {
				host = request.URL.Host
			}
			fmt.Fprintf(&buffer, "host: %s", host)
		default:
			fmt.Fprintf(&buffer, "%s: %s", header, strings.Join(request.Header.Values(header), ", "))
		}
	}
	return buffer.String()
}

func splitParameters(header string) []string {
	var parts []string
	quoted, start := false, 0
	for index, character := range header {
		switch {
		case character == '"':
			quoted = !quoted
		case character == ',' && !quoted:
			parts = append(parts, header[start:index])
			start = index + 1
		}
	}
	return append(parts, header[start:])
}

// KeyOwner returns the actor id a key id belongs to: Mastodon and most
// servers use "<actor>#main-key".
func KeyOwner(keyID string) string {
	owner, _, _ := strings.Cut(keyID, "#")
	return owner
}
