package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// A reverse bridge exposes only the scoped device-link ingress, on the
// gateway's own loopback. SSH remains the transport, not a second enrollment.
type ReverseSSHLink struct {
	Name       string `json:"name"`
	Target     string `json:"target"`
	SSHPort    int    `json:"ssh_port"`
	Identity   string `json:"identity,omitempty"`
	Config     string `json:"config,omitempty"`
	RemotePort int    `json:"remote_port"`
	ScopedPort int    `json:"scoped_port"`
}
type reverseTunnel struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (s *Store) SaveReverseSSHLink(v ReverseSSHLink) error {
	if !validName.MatchString(v.Name) || v.RemotePort < 1024 || v.RemotePort > 65535 || v.ScopedPort < 1 || v.ScopedPort > 65535 || v.Target == "" || strings.HasPrefix(v.Target, "-") || strings.ContainsAny(v.Target, " \t\r\n\x00") {
		return errors.New("无效 SSH 回连桥")
	}
	dir := filepath.Join(s.Dir, "reverse-links")
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	raw, e := json.Marshal(v)
	if e != nil {
		return e
	}
	return privateFile(filepath.Join(dir, v.Name+".json"), raw)
}
func (s *Store) RemoveReverseSSHLink(name string) {
	if !validName.MatchString(name) {
		return
	}
	file := filepath.Join(s.Dir, "reverse-links", name+".json")
	if b, e := os.ReadFile(file); e == nil {
		var v ReverseSSHLink
		if json.Unmarshal(b, &v) == nil {
			s.RemoveGeneratedSSHIdentity(v.Identity)
		}
	}
	_ = os.Remove(file)
	if s.SSH != nil {
		s.SSH.Stop(name)
	}
}
func (s *Store) RemoveGeneratedSSHIdentity(identity string) {
	if identity == "" {
		return
	}
	dir := filepath.Dir(identity)
	rel, e := filepath.Rel(s.Dir, dir)
	if e == nil && filepath.Base(identity) == "id_ed25519" && strings.HasPrefix(rel, "ssh-device-") && filepath.Base(rel) == rel {
		_ = os.RemoveAll(dir)
	}
}
func (p *SSHPool) EnsureReverse(v ReverseSSHLink) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.reverse == nil {
		p.reverse = map[string]*reverseTunnel{}
	}
	if cur := p.reverse[v.Name]; cur != nil {
		select {
		case <-cur.done:
			delete(p.reverse, v.Name)
		default:
			return nil
		}
	}
	bin, e := executable("ssh")
	if e != nil {
		return e
	}
	args := []string{"-N", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=accept-new", "-o", "ExitOnForwardFailure=yes", "-o", "ConnectTimeout=8", "-o", "ServerAliveInterval=10", "-o", "ServerAliveCountMax=2", "-o", "ControlMaster=no", "-o", "ControlPath=none"}
	if v.Config != "" {
		args = append(args, "-F", v.Config, "-o", "UserKnownHostsFile="+filepath.Join(filepath.Dir(v.Config), "known_hosts"))
	}
	if v.Identity != "" {
		args = append(args, "-i", v.Identity, "-o", "IdentitiesOnly=yes")
	}
	if v.SSHPort > 0 {
		args = append(args, "-p", strconv.Itoa(v.SSHPort))
	}
	args = append(args, "-R", fmt.Sprintf("127.0.0.1:%d:127.0.0.1:%d", v.RemotePort, v.ScopedPort), "--", v.Target)
	cmd := exec.Command(bin, args...)
	cmd.Env = cleanEnv()
	if e = cmd.Start(); e != nil {
		return e
	}
	cur := &reverseTunnel{cmd: cmd, done: make(chan struct{})}
	p.reverse[v.Name] = cur
	go func() { _ = cmd.Wait(); close(cur.done) }()
	return nil
}
func (s *Store) RunReverseSSHLinks(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		files, _ := filepath.Glob(filepath.Join(s.Dir, "reverse-links", "*.json"))
		for _, file := range files {
			b, e := os.ReadFile(file)
			if e != nil {
				continue
			}
			var v ReverseSSHLink
			if json.Unmarshal(b, &v) != nil || !validName.MatchString(v.Name) {
				continue
			}
			n, e := s.Node(v.Name)
			if e != nil || n.Mode != "callback_gateway" {
				continue
			}
			if ctx.Err() != nil {
				return
			}
			_ = s.SSH.EnsureReverse(v)
			if _, e = s.Node(v.Name); e != nil {
				s.SSH.Stop(v.Name)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
