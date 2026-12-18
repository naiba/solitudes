package solitudes

import "testing"

// JIT is turned off after connecting, never as a startup parameter:
// PgBouncer and other poolers refuse startup parameters they do not know
// ("unsupported startup parameter: jit"), and the site could not connect.
func TestDatabaseConnectionsSendNoJITStartupParameter(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgres://site:secret@127.0.0.1:5432/site":        "off",
		"postgres://site:secret@127.0.0.1:5432/site?jit=on": "on",
	} {
		config, jit, err := databaseConnectionConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if value, sent := config.RuntimeParams["jit"]; sent {
			t.Errorf("%s: jit=%s is sent as a startup parameter", dsn, value)
		}
		if jit != want {
			t.Errorf("%s: jit is %q, want %q", dsn, jit, want)
		}
	}
}
