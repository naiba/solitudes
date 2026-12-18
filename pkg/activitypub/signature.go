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
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ContentType is the media type of ActivityPub documents.
const ContentType = "application/activity+json"

// PublicAudience addresses an activity to everyone.
const PublicAudience = "https://www.w3.org/ns/activitystreams#Public"

// The signing time window, Mastodon's: a signature is good until its
// signed (expires), or signatureLifetime after it was made when it gives
// none, and never longer than maxSignatureLifetime; clockSkewMargin is
// allowed either side for clocks that differ. A flat twelve hours either
// side of the signing time let a captured request be replayed for half a
// day, and accepted one dated twelve hours ahead.
const (
	signatureLifetime    = 5 * time.Minute
	maxSignatureLifetime = 12 * time.Hour
	clockSkewMargin      = time.Hour
)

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
	hashed := sha256.Sum256([]byte(buildSigningString(request, headers, nil)))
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
	// Created and Expires are the (created) and (expires) parameters of
	// an hs2019 signature, as Unix seconds (a decimal is allowed); empty
	// when not given. Only checked when the signature covers them.
	Created, Expires string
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
	parameters := &SignatureParameters{KeyID: values["keyid"], Headers: headers, Signature: signature, Created: values["created"], Expires: values["expires"]}
	// created and expires are read by checkSigningTime, and only when
	// signed: an unsigned one says nothing and a malformed one, refused
	// here, failed a signature that never used it.
	return parameters, nil
}

// Verify checks a signed request against the signer's public key. It
// requires (request-target) and host to be signed so a signature cannot
// be replayed against another path or host, a signing time within its
// window (a signed Date, or the (created) of an hs2019 signature, see
// checkSigningTime), and, for a body, a signed Digest whose SHA-256
// matches it.
// Only a signed Date was taken: servers signing with (created) instead,
// as hs2019 allows, were refused.
func Verify(request *http.Request, body []byte, parameters *SignatureParameters, publicPEM string) error {
	key, err := ParsePublicKey(publicPEM)
	if err != nil {
		return err
	}
	if err := CheckSignatureHeaders(request, body, parameters); err != nil {
		return err
	}
	hashed := sha256.Sum256([]byte(buildSigningString(request, parameters.Headers, parameters)))
	return rsa.VerifyPKCS1v15(key, crypto.SHA256, hashed[:], parameters.Signature)
}

// CheckSignatureHeaders rejects requests that cannot possibly verify before
// an inbox spends an outbound request fetching an unknown key.
func CheckSignatureHeaders(request *http.Request, body []byte, parameters *SignatureParameters) error {
	signed := map[string]bool{}
	for _, header := range parameters.Headers {
		signed[header] = true
	}
	for _, required := range []string{"(request-target)", "host"} {
		if !signed[required] {
			return fmt.Errorf("signature does not cover %s", required)
		}
	}
	if err := checkSigningTime(request, parameters, signed); err != nil {
		return err
	}
	if body != nil {
		if !signed["digest"] {
			return errors.New("signature does not cover the body digest")
		}
		if !digestMatches(request.Header.Values("Digest"), body) {
			return errors.New("body digest does not match")
		}
	}
	return nil
}

// checkSigningTime checks the signature is within its time window (see
// signatureLifetime): made at its (created) when signed, at its signed
// Date otherwise, and good until its (expires) when signed.
func checkSigningTime(request *http.Request, parameters *SignatureParameters, signed map[string]bool) error {
	now := time.Now()
	var created time.Time
	switch {
	case signed["(created)"]:
		at, err := signatureTime(parameters.Created)
		if err != nil {
			return fmt.Errorf("signature (created): %w", err)
		}
		created = at
	case signed["date"]:
		date, err := http.ParseTime(request.Header.Get("Date"))
		if err != nil {
			return errors.New("missing or invalid Date header")
		}
		created = date
	default:
		return errors.New("signature covers neither date nor (created)")
	}
	expires := created.Add(signatureLifetime)
	if signed["(expires)"] {
		at, err := signatureTime(parameters.Expires)
		if err != nil {
			return fmt.Errorf("signature (expires): %w", err)
		}
		// Clock skew cannot make an inverted interval valid.
		if at.Before(created) {
			return fmt.Errorf("signature expires before creation")
		}
		expires = at
	}
	if limit := created.Add(maxSignatureLifetime); expires.After(limit) {
		expires = limit
	}
	if created.After(now.Add(clockSkewMargin)) {
		return errors.New("signature is dated in the future")
	}
	if now.After(expires.Add(clockSkewMargin)) {
		return errors.New("signature has expired")
	}
	return nil
}

// signatureTime reads a (created) or (expires) parameter: Unix seconds,
// which hs2019 allows to carry a decimal fraction ("1765000000.5"); read
// as whole seconds only, such a signature was refused.
func signatureTime(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, errors.New("signed without being given")
	}
	seconds, err := strconv.ParseFloat(value, 64)
	// Beyond 2^40 seconds (some 34,000 years) is no time a server signs
	// at, and would overflow the conversion below.
	if err != nil || math.IsNaN(seconds) || math.Abs(seconds) > 1<<40 {
		return time.Time{}, errors.New("malformed")
	}
	whole, fraction := math.Modf(seconds)
	return time.Unix(int64(whole), int64(fraction*1e9)), nil
}

// digestMatches reports whether the Digest header lists the body's
// SHA-256. The header may list several digests ("SHA-256=..., SHA-512=...")
// and name the algorithm in any case; compared as a whole with ours, a
// valid header written so was refused.
func digestMatches(values []string, body []byte) bool {
	sum := sha256.Sum256(body)
	want := base64.StdEncoding.EncodeToString(sum[:])
	for _, value := range values {
		for _, entry := range strings.Split(value, ",") {
			algorithm, digest, ok := strings.Cut(strings.TrimSpace(entry), "=")
			if ok && strings.EqualFold(algorithm, "SHA-256") && digest == want {
				return true
			}
		}
	}
	return false
}

// buildSigningString builds the string a signature covers. parameters
// gives the (created) and (expires) of an hs2019 signature; nil when
// signing.
func buildSigningString(request *http.Request, headers []string, parameters *SignatureParameters) string {
	var buffer bytes.Buffer
	for index, header := range headers {
		if index > 0 {
			buffer.WriteByte('\n')
		}
		switch header {
		case "(request-target)":
			// Sign the exact wire target, including a root slash or empty query.
			target := request.URL.RequestURI()
			fmt.Fprintf(&buffer, "(request-target): %s %s", strings.ToLower(request.Method), target)
		case "host":
			host := request.Host
			if host == "" {
				host = request.URL.Host
			}
			fmt.Fprintf(&buffer, "host: %s", host)
		case "(created)", "(expires)":
			value := ""
			if parameters != nil {
				value = parameters.Created
				if header == "(expires)" {
					value = parameters.Expires
				}
			}
			fmt.Fprintf(&buffer, "%s: %s", header, value)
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
