package router

import (
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

// A block names a server or an account as activities name them, however
// it was typed. A server typed as an address kept its final dot
// ("https://spam.example./" stored "spam.example."), one in other letters
// stayed in Unicode, and one typed with a port kept it: none of them
// blocked anything. A server name that is not a domain name is refused.
func TestBlockTargetsAreWrittenAsActivitiesNameThem(t *testing.T) {
	for _, check := range []struct{ raw, kind, target string }{
		{"https://Spam.Example./", model.FediverseBlockDomain, "spam.example"},
		{"spam.example.", model.FediverseBlockDomain, "spam.example"},
		{"HTTPS://Evil.Example.:443/users/x#main-key", model.FediverseBlockActor, "https://evil.example/users/x"},
		{"http://evil.example:8080/users/x", model.FediverseBlockActor, "http://evil.example:8080/users/x"},
		{"例子.测试", model.FediverseBlockDomain, "xn--fsqu00a.xn--0zwm56d"},
		{"https://例子.测试/", model.FediverseBlockDomain, "xn--fsqu00a.xn--0zwm56d"},
		{"https://例子.测试/users/x", model.FediverseBlockActor, "https://xn--fsqu00a.xn--0zwm56d/users/x"},
		{"spam.example:8080", model.FediverseBlockDomain, "spam.example"},
	} {
		kind, target, err := parseBlockTarget(check.raw)
		if err != nil || kind != check.kind || target != check.target {
			t.Errorf("%s: %s %q %v, want %s %q", check.raw, kind, target, err, check.kind, check.target)
		}
	}
	for _, raw := range []string{"bad_name.example", "https://bad_name.example/users/x", "@name@example.social", "localhost", "a..example", "https://.example/alice"} {
		if kind, target, err := parseBlockTarget(raw); err == nil {
			t.Errorf("%s was taken as %s %q", raw, kind, target)
		}
	}
	// What arrives is matched however its server name is written.
	list := &fediverseBlockList{domains: map[string]bool{"xn--fsqu00a.xn--0zwm56d": true}, actors: map[string]bool{"https://evil.example/users/x": true}}
	if !list.url("https://例子.测试/inbox") || !list.actor("https://EVIL.example/users/x") || list.actor("https://evil.example/users/y") {
		t.Error("a block did not match the forms its server is written in")
	}
}
