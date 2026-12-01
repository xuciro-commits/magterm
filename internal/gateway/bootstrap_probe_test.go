package gateway

import (
	"encoding/json"
	"os/exec"
	"testing"
)

func TestBootstrapPolicy(t *testing.T) {
	c := BootstrapCapabilities{NativeReady: true, OS: "linux", Arch: "amd64", Stream: true, Download: true}
	for _, v := range []struct {
		p      BootstrapPolicy
		method string
	}{
		{BootstrapPolicy{}, "manual"},
		{BootstrapPolicy{HostAdapter: true}, "host_adapter_required"},
		{BootstrapPolicy{Native: true}, "native_existing"},
	} {
		if got := PlanBootstrap(c, v.p); got.Method != v.method {
			t.Fatal(got)
		}
	}
	c.NativeReady = false
	for _, v := range []struct {
		p      BootstrapPolicy
		method string
	}{
		{BootstrapPolicy{Native: true, Stream: true}, "manual"},
		{BootstrapPolicy{Native: true, Install: true, Stream: true, Download: true}, "native_stream"},
		{BootstrapPolicy{Native: true, Install: true, Download: true}, "native_download"},
		{BootstrapPolicy{Native: false, Install: true, Stream: true, HostAdapter: true}, "host_adapter_required"},
	} {
		if got := PlanBootstrap(c, v.p); got.Method != v.method {
			t.Fatal(got)
		}
	}
}
func TestBootstrapProbeSources(t *testing.T) {
	for _, v := range []struct{ runtime, program, flag string }{{"shell", "sh", "-c"}, {"python", "python3", "-c"}, {"node", "node", "-e"}} {
		t.Run(v.runtime, func(t *testing.T) {
			bin, e := exec.LookPath(v.program)
			if e != nil {
				t.Skip("runtime unavailable")
			}
			source, e := BootstrapProbeSource(v.runtime)
			if e != nil {
				t.Fatal(e)
			}
			out, e := exec.Command(bin, v.flag, source).Output()
			if e != nil {
				t.Fatal(e)
			}
			var got map[string]any
			if e = json.Unmarshal(out, &got); e != nil || got["runtime"] != v.runtime || got["network"] != "unknown" || got["policy"] != "unknown" {
				t.Fatal("invalid observation", e)
			}
		})
	}
}
