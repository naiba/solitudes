package router

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image/png"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mojocn/base64Captcha"
)

func TestCaptchaChallengeSingleUse(t *testing.T) {
	t.Setenv("SOLITUDES_E2E", "")
	previous := captchaStore
	captchaStore = base64Captcha.NewMemoryStore(32, time.Minute)
	t.Cleanup(func() { captchaStore = previous })
	app := newTestRouter()
	app.Get("/captcha", generateCaptcha)
	issue := func() (string, string) {
		t.Helper()
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest("GET", "/captcha", nil))
		var fields map[string]string
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &fields) != nil || len(fields) != 2 {
			t.Fatalf("captcha response: %d, %d fields", rec.Code, len(fields))
		}
		id := fields["captchaId"]
		answer := captchaStore.Get(id, false)
		if id == "" || answer == "" {
			t.Fatal("missing stored challenge")
		}
		image, ok := strings.CutPrefix(fields["captchaImage"], "data:image/png;base64,")
		data, err := base64.StdEncoding.DecodeString(image)
		if !ok || err != nil {
			t.Fatalf("invalid image data: %v", err)
		}
		decoded, err := png.Decode(bytes.NewReader(data))
		if err != nil || decoded.Bounds().Dx() != 240 || decoded.Bounds().Dy() != 80 {
			t.Fatalf("captcha dimensions or format: %v", err)
		}
		return id, answer
	}
	id, answer := issue()
	if verifyCaptcha("", answer) || verifyCaptcha(id, "") || verifyCaptcha(id, "incorrect") || verifyCaptcha(id, answer) {
		t.Fatal("invalid or previously attempted captcha accepted")
	}
	fresh, valid := issue()
	if fresh == id {
		t.Fatal("reused captcha ID")
	}
	results := make(chan bool, 2)
	start := make(chan struct{})
	for range 2 {
		go func() { <-start; results <- verifyCaptcha(fresh, valid) }()
	}
	close(start)
	if a, b := <-results, <-results; a == b || verifyCaptcha(fresh, valid) {
		t.Errorf("one answer should succeed exactly once: %v %v", a, b)
	}
}
