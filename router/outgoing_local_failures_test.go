package router

import (
	"errors"
	"net"
	"net/http"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/naiba/solitudes/pkg/egress"
)

// An image this site cannot fetch through its proxy is not remembered as
// the image's failure: recorded, the image was not asked for again for
// half an hour after the proxy came back.
func TestImageProxyDoesNotBlameTheImageForThisSitesProxy(t *testing.T) {
	host, _ := imageHost(t)
	app := imageProxyApp(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := listener.Addr().String()
	listener.Close()
	if err := egress.Configure("http://" + closed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { egress.Configure("") })
	raw := host.URL + "/cat.png"
	if response := getImage(t, app, proxiedImageURL(raw)); response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("an image this site could not fetch: %d, want 503", response.StatusCode)
	}
	if entry, err := readImageEntry(imageCacheName(raw)); err == nil && entry.Failure != "" {
		t.Fatalf("this site's failure was recorded as the image's: %+v", entry)
	}
}

// An activity the database refuses as data (SQLSTATE class 22, such as a
// NUL byte in text) is refused (400): answered 503, the sender sent it
// again and again, refused each time.
func TestInboxRefusesWhatTheDatabaseRefusesAsData(t *testing.T) {
	for code, want := range map[string]int{"22021": http.StatusBadRequest, "22001": http.StatusBadRequest, "40001": http.StatusServiceUnavailable, "57014": http.StatusServiceUnavailable} {
		if got := inboxErrorStatus(&pgconn.PgError{Code: code}); got != want {
			t.Errorf("SQLSTATE %s: %d, want %d", code, got, want)
		}
	}
	if got := inboxErrorStatus(errors.New("connection reset")); got != http.StatusServiceUnavailable {
		t.Errorf("another error: %d, want 503", got)
	}
}

// A database error met while doing outgoing work is this site's, except
// what the database refuses as data (SQLSTATE class 22): that came from
// the other side and is refused again at every try. Taken for this site's,
// a feed entry with a NUL character had its feed read again every five
// minutes for three days.
func TestDatabaseFailuresOfOutgoingWorkAreToldApart(t *testing.T) {
	for code, local := range map[string]bool{"22021": false, "22001": false, "40001": true, "57014": true, "23505": true} {
		if got := egress.IsLocal(outgoingDatabaseFailure(&pgconn.PgError{Code: code})); got != local {
			t.Errorf("SQLSTATE %s: this site's %v, want %v", code, got, local)
		}
	}
	if !egress.IsLocal(outgoingDatabaseFailure(errors.New("connection reset"))) {
		t.Error("a lost connection is not this site's")
	}
	if outgoingDatabaseFailure(nil) != nil {
		t.Error("no error became one")
	}
}
