package acpagent

import (
	"runtime/debug"
	"testing"
)

func TestBuildVersion(t *testing.T) {
	vcs := func(rev, modified string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified}}
	}
	tests := []struct {
		name string
		info *debug.BuildInfo
		want string
	}{
		{"no build info", nil, "devel"},
		{"go install @version", &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "v0.2.0"}}, "v0.2.0"},
		{"required by a harness", &debug.BuildInfo{
			Main: debug.Module{Path: "example.com/harness", Version: "v1.0.0"},
			Deps: []*debug.Module{{Path: modulePath, Version: "v0.3.1"}},
		}, "v0.3.1"},
		{"replaced", &debug.BuildInfo{
			Main: debug.Module{Path: "example.com/harness"},
			Deps: []*debug.Module{{Path: modulePath, Version: "v0.3.1", Replace: &debug.Module{Path: "../acp-mcp"}}},
		}, "v0.3.1"},
		{"checkout", &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "(devel)"}, Settings: vcs("9c47836aabbccddeeff", "false")}, "devel-9c47836aabbc"},
		{"dirty checkout", &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "(devel)"}, Settings: vcs("9c47836aabbccddeeff", "true")}, "devel-9c47836aabbc+dirty"},
		{"no vcs", &debug.BuildInfo{Main: debug.Module{Path: modulePath, Version: "(devel)"}}, "devel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildVersion(tt.info); got != tt.want {
				t.Errorf("buildVersion = %q, want %q", got, tt.want)
			}
		})
	}
}
