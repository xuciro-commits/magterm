package main

import (
	"encoding/json"
	"flag"
	"os/exec"
	"strings"
)

func runPermissions(args []string) error {
	f := flag.NewFlagSet("permissions", flag.ContinueOnError)
	req := f.Bool("request", false, "触发原生 macOS 权限申请弹窗（辅助功能、屏幕录制、System Events 自动化）")
	if e := f.Parse(args); e != nil {
		return e
	}
	py := `
import ctypes, json, os, subprocess

ap = ctypes.CDLL('/System/Library/Frameworks/ApplicationServices.framework/ApplicationServices')
cg = ctypes.CDLL('/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics')
cf = ctypes.CDLL('/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation')
lib = ctypes.CDLL('/usr/lib/libSystem.B.dylib')

ap.AXIsProcessTrusted.restype = ctypes.c_bool
cg.CGPreflightScreenCaptureAccess.restype = ctypes.c_bool
lib.responsibility_get_pid_responsible_for_pid.argtypes = [ctypes.c_int]
lib.responsibility_get_pid_responsible_for_pid.restype = ctypes.c_int

req = os.environ.get('QR_REQUEST_PERMS') == '1'
if req:
    cf.CFDictionaryCreate.argtypes = [
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.c_long,
        ctypes.c_void_p,
        ctypes.c_void_p,
    ]
    cf.CFDictionaryCreate.restype = ctypes.c_void_p
    ap.AXIsProcessTrustedWithOptions.argtypes = [ctypes.c_void_p]
    ap.AXIsProcessTrustedWithOptions.restype = ctypes.c_bool

    key = ctypes.c_void_p.in_dll(ap, 'kAXTrustedCheckOptionPrompt')
    val = ctypes.c_void_p.in_dll(cf, 'kCFBooleanTrue')
    kcb = ctypes.addressof(ctypes.c_void_p.in_dll(cf, 'kCFTypeDictionaryKeyCallBacks'))
    vcb = ctypes.addressof(ctypes.c_void_p.in_dll(cf, 'kCFTypeDictionaryValueCallBacks'))
    keys = (ctypes.c_void_p * 1)(key.value)
    vals = (ctypes.c_void_p * 1)(val.value)
    opts = cf.CFDictionaryCreate(None, keys, vals, 1, kcb, vcb)
    ap.AXIsProcessTrustedWithOptions(opts)

    if not cg.CGPreflightScreenCaptureAccess():
        subprocess.Popen(['/usr/bin/python3', '-c',
            'import ctypes; cg=ctypes.CDLL("/System/Library/Frameworks/CoreGraphics.framework/CoreGraphics"); cg.CGRequestScreenCaptureAccess()'],
            start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    subprocess.Popen(['/usr/bin/osascript', '-e', 'tell application "System Events" to return name'],
        start_new_session=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

rpid = lib.responsibility_get_pid_responsible_for_pid(os.getpid())
rpath = subprocess.run(['ps', '-p', str(rpid), '-o', 'comm='], capture_output=True, text=True).stdout.strip()
cs = subprocess.run(['codesign', '-dvv', '/Applications/QuickRun.app'], capture_output=True, text=True).stderr
auth, team = '', ''
for line in cs.splitlines():
    if line.startswith('Authority=') and not auth:
        auth = line.split('=', 1)[1]
    elif line.startswith('TeamIdentifier='):
        team = line.split('=', 1)[1]

print(json.dumps({
    'responsible_pid': rpid,
    'responsible_executable': rpath,
    'app_bundle': '/Applications/QuickRun.app',
    'authority': auth,
    'team_identifier': team,
    'accessibility': bool(ap.AXIsProcessTrusted()),
    'screen_capture': bool(cg.CGPreflightScreenCaptureAccess()),
    'requested': req,
}))
`
	cmd := exec.Command("/usr/bin/python3", "-c", py)
	if *req {
		cmd.Env = append(cmd.Environ(), "QR_REQUEST_PERMS=1")
	}
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &v); err != nil {
		return err
	}
	return printJSON(v)
}
