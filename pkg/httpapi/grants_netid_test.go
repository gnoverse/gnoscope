package httpapi

import (
	"testing"

	"github.com/gnoverse/gnoscope/pkg/config"
)

func TestResolveGrantsPayNetwork(t *testing.T) {
	cases := []struct {
		name string
		ids  []string
		want string
	}{
		{"default config", []string{"gnoland1", "onyx"}, "gnoland1"},
		{"gnoscope.com config", []string{"mainnet", "onyx"}, "mainnet"},
		{"both, gnoland1 wins", []string{"mainnet", "gnoland1"}, "gnoland1"},
		{"neither", []string{"onyx"}, "gnoland1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var ns []config.NetworkConfig
			for _, id := range c.ids {
				ns = append(ns, config.NetworkConfig{ID: id})
			}
			if got := resolveGrantsPayNetwork(ns); got != c.want {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
