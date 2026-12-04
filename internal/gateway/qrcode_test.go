package gateway

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestQRCodeEncodeAndAppleVisionDecode(t *testing.T) {
	want := "https://mcp.msru.cn/m/in_fe0c79ccd672407f1830/?p=mp_849201abcdef1234"
	svg, err := EncodeQRSVG(want)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(svg, "<svg ") || !strings.HasSuffix(svg, "</svg>") {
		t.Fatalf("unexpected SVG wrapper: %s", svg[:40])
	}
	mat, err := EncodeQRMatrix(want)
	if err != nil {
		t.Fatal(err)
	}
	if len(mat) < 29 {
		t.Fatalf("unexpected matrix size: %d", len(mat))
	}

	icon := MobileTouchIconPNG()
	if len(icon) < 200 {
		t.Fatalf("touch icon PNG too small: %d", len(icon))
	}

	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("swift"); err == nil {
			n := len(mat)
			scale := 8
			quiet := 4
			dim := (n + quiet*2) * scale
			img := image.NewGray(image.Rect(0, 0, dim, dim))
			for y := 0; y < dim; y++ {
				for x := 0; x < dim; x++ {
					img.SetGray(x, y, color.Gray{Y: 255})
				}
			}
			for r := 0; r < n; r++ {
				for c := 0; c < n; c++ {
					if mat[r][c] {
						for dy := 0; dy < scale; dy++ {
							for dx := 0; dx < scale; dx++ {
								img.SetGray((c+quiet)*scale+dx, (r+quiet)*scale+dy, color.Gray{Y: 0})
							}
						}
					}
				}
			}
			pngPath := filepath.Join(t.TempDir(), "qr.png")
			f, err := os.Create(pngPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := png.Encode(f, img); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			_ = f.Close()

			swiftSrc := `import Foundation
import Vision
import AppKit
let url = URL(fileURLWithPath: CommandLine.arguments[1])
guard let img = NSImage(contentsOf: url), let cg = img.cgImage(forProposedRect: nil, context: nil, hints: nil) else { exit(2) }
let req = VNDetectBarcodesRequest()
req.symbologies = [.qr]
try VNImageRequestHandler(cgImage: cg, options: [:]).perform([req])
for r in (req.results ?? []) {
    if let p = r.payloadStringValue { print(p) }
}`
			swiftFile := filepath.Join(t.TempDir(), "decode.swift")
			_ = os.WriteFile(swiftFile, []byte(swiftSrc), 0600)
			// Vision may emit hardware fallback diagnostics on stderr inside a VM.
			// Only stdout carries decoded payloads; keep exact equality and
			// retain stderr for diagnosing decoder failures.
			cmd := exec.Command("swift", swiftFile, pngPath)
			var diagnostics bytes.Buffer
			cmd.Stderr = &diagnostics
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("swift Vision QR decode failed: %v stdout=%q stderr=%q", err, out, diagnostics.String())
			}
			got := strings.TrimSpace(string(out))
			if got != want {
				t.Fatalf("Vision QR decoded %q, want %q; stderr=%q", got, want, diagnostics.String())
			}
		}
	}
}
