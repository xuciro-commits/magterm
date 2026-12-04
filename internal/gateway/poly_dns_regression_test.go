package gateway

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// The endpoint discovers only local interface addresses. Hostname resolution
// can block a .local host before the authenticated relay handshake (33c2109).
func TestPythonLocalAddressDiscoveryDoesNotResolveHostname(t *testing.T) {
	py, e := exec.LookPath("python3")
	if e != nil {
		t.Skip("python3 unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const probe = `import ast,ipaddress,re,socket,subprocess,sys
from unittest.mock import patch,MagicMock
tree=ast.parse(sys.stdin.read())
tree.body=[n for n in tree.body if isinstance(n,ast.FunctionDef) and n.name in ("private_address","local_addresses")]
assert len(tree.body)==2
exec(compile(tree,"poly_agent.py","exec"))
sock=MagicMock()
sock.__enter__.return_value=sock
sock.getsockname.return_value=("192.168.1.9",1234)
def fail_dns(*a,**kw):
 raise AssertionError("discovery must not perform hostname resolution")
for IS_WIN,output,expected in [
 (False,b"inet 10.1.2.3\ninet 100.64.2.4\ninet 127.0.0.1\ninet 203.0.113.9\n",["10.1.2.3","100.64.2.4","192.168.1.9"]),
 (True,b"IPv4 Address. . . : 172.16.2.3\nIPv4 Address. . . : 127.0.0.1\n",["172.16.2.3","192.168.1.9"]),
]:
 with patch.object(socket,"socket",return_value=sock),patch.object(socket,"gethostbyname_ex",side_effect=fail_dns),patch.object(socket,"gethostbyname",side_effect=fail_dns),patch.object(socket,"getaddrinfo",side_effect=fail_dns),patch.object(socket,"getfqdn",side_effect=fail_dns),patch.object(subprocess,"check_output",return_value=output):
  assert local_addresses()==expected,local_addresses()
 sock.connect.assert_called_with(("192.0.2.1",9))
`
	cmd := exec.CommandContext(ctx, py, "-c", probe)
	cmd.Stdin = strings.NewReader(pythonPolyAgent)
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("local discovery: %v %s", e, b)
	}
}
