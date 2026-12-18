package model

import (
	"reflect"
	"testing"
)

// Settings are changed on a clone that replaces the running configuration.
// A clone sharing the theme settings or the proxy list with the running
// configuration changed it while requests read it.
func TestConfigCloneSharesNothingChangeable(t *testing.T) {
	running := &Config{TrustedProxies: []string{"10.0.0.1"}}
	running.Site.ThemeConfig = map[string]interface{}{
		"links":  []interface{}{"one", map[string]interface{}{"name": "two"}},
		"nested": map[string]interface{}{"color": "dark"},
	}
	want := &Config{TrustedProxies: []string{"10.0.0.1"}}
	want.Site.ThemeConfig = map[string]interface{}{
		"links":  []interface{}{"one", map[string]interface{}{"name": "two"}},
		"nested": map[string]interface{}{"color": "dark"},
	}
	clone := running.Clone()
	if !reflect.DeepEqual(clone, running) {
		t.Fatalf("clone %+v differs from %+v", clone, running)
	}
	clone.TrustedProxies[0] = "10.0.0.2"
	clone.Site.ThemeConfig["added"] = true
	clone.Site.ThemeConfig["nested"].(map[string]interface{})["color"] = "light"
	links := clone.Site.ThemeConfig["links"].([]interface{})
	links[0] = "changed"
	links[1].(map[string]interface{})["name"] = "changed"
	if !reflect.DeepEqual(running, want) {
		t.Fatalf("changing the clone changed the running configuration: %+v", running.Site.ThemeConfig)
	}
}
