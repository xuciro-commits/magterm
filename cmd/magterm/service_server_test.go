package main

import (
	"strings"
	"testing"
)

func TestServerServiceConfig(t *testing.T) {
	c := serverServiceConfig{User: "fixture", Home: "/Users/fixture", State: "/Users/fixture/.magterm", Binary: "/opt/magterm/bin/magterm"}
	mac, e := renderServerService("darwin", c)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"dev.magterm.server", "<key>UserName</key><string>fixture</string>", "<key>KeepAlive</key><true/>", "<key>RunAtLoad</key><true/>", "<key>MAGTERM_HOME</key>", "<key>HOME</key>"} {
		if !strings.Contains(mac, s) {
			t.Fatal("missing", s)
		}
	}
	if strings.Contains(mac, "AssociatedBundleIdentifiers") || strings.Contains(mac, "gui/") || strings.Contains(mac, "StandardOutPath") {
		t.Fatal("GUI dependency or privileged log path", mac)
	}
	linux, e := renderServerService("linux", c)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range []string{"User=fixture", "WorkingDirectory=/Users/fixture\n", "WantedBy=multi-user.target", "Environment=MAGTERM_SERVICE_ROLE=server", "Restart=always", `Environment="MAGTERM_HOME=/Users/fixture/.magterm"`} {
		if !strings.Contains(linux, s) {
			t.Fatal(s, linux)
		}
	}
	for _, bad := range []serverServiceConfig{{User: "root", Home: c.Home, State: c.State, Binary: c.Binary}, {User: "fixture", Home: c.Home, State: "relative", Binary: c.Binary}, {User: "fixture", Home: c.Home, State: c.State, Binary: "/tmp/a\nUser=root"}} {
		if _, e = renderServerService("darwin", bad); e == nil {
			t.Fatal("invalid config accepted")
		}
	}
	c.Home = "/Users/a&b"
	c.State = c.Home + "/.magterm"
	mac, e = renderServerService("darwin", c)
	if e != nil || !strings.Contains(mac, "a&amp;b") {
		t.Fatal("plist escaping", e)
	}
}
