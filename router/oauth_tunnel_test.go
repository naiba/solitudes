package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/solitudes/pkg/egress"
)

// The proxy drops CONNECT before a code can be sent, or drops the reply
// after reading it. Only the former is safe to repeat.
func TestOAuthExchangeAcrossTunnels(t *testing.T) {
	for _, lost := range []bool{true, false} {
		t.Run(fmt.Sprint("lost response ", lost), func(t *testing.T) {
			var tunnels, sent atomic.Int32
			p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, b, _ := w.(http.Hijacker).Hijack()
				defer c.Close()
				if r.Method != "CONNECT" || r.Host != "login.example:80" {
					t.Error("unexpected CONNECT")
					return
				}
				if tunnels.Add(1) < 3 && !lost {
					return
				}
				c.SetDeadline(time.Now().Add(time.Second))
				io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
				request, err := http.ReadRequest(b.Reader)
				if err != nil {
					t.Error(err)
					return
				}
				body, err := io.ReadAll(request.Body)
				if string(body) != "code=one-use" || err != nil {
					t.Error("exchange", err)
				}
				sent.Add(1)
				if !lost {
					io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nOK")
				}
			}))
			defer p.Close()
			if err := egress.Configure(p.URL); err != nil {
				t.Fatal(err)
			}
			defer egress.Configure("")
			client := loginProviderClient()
			defer client.CloseIdleConnections()
			res, err := client.Post("http://login.example/token", "application/x-www-form-urlencoded", strings.NewReader("code=one-use"))
			if res != nil {
				res.Body.Close()
			}
			if (err != nil) != lost || sent.Load() != 1 || lost && tunnels.Load() != 1 || !lost && tunnels.Load() != 3 {
				t.Fatal(err, tunnels.Load(), sent.Load())
			}
		})
	}
}
