package acpagent

import "runtime/debug"

const modulePath = "github.com/ChristopherDavenport/acp-mcp"

// Version is reported to agents as the client's version and by acp-mcp
// as its own. It comes from the build: the module's version when
// installed with go install or required by another module, else the
// version go build stamps from the checkout. Set it with
// -ldflags "-X github.com/ChristopherDavenport/acp-mcp/acpagent.Version=v1.2.3"
// to override that.
var Version string

func init() {
	if Version == "" {
		info, _ := debug.ReadBuildInfo()
		Version = buildVersion(info)
	}
}

// buildVersion is this module's version in info, or "devel" when the
// build recorded none.
func buildVersion(info *debug.BuildInfo) string {
	if info == nil {
		return "devel"
	}
	mods := append([]*debug.Module{&info.Main}, info.Deps...)
	for _, m := range mods {
		if m.Path != modulePath {
			continue
		}
		if m.Replace != nil && m.Replace.Version != "" {
			return m.Replace.Version
		}
		if m.Version != "" && m.Version != "(devel)" {
			return m.Version
		}
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch {
		case s.Key == "vcs.revision" && len(s.Value) >= 12:
			rev = s.Value[:12]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "+dirty"
		}
	}
	if rev == "" {
		return "devel"
	}
	return "devel-" + rev + dirty
}
