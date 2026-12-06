//go:build windows

package ptycore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"golang.org/x/sys/windows"
	"os"
	"strconv"
	"time"
	"unicode/utf16"
	"unsafe"
)

var readConsoleInputW = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

type consoleInputRecord struct {
	Kind    uint16
	_       uint16
	Down    int32
	Repeat  uint16
	Key     uint16
	Scan    uint16
	Char    uint16
	Control uint32
}

func RunTerminalWait(args []string) error {
	if len(args) != 3 {
		return errors.New("invalid terminal wait arguments")
	}
	prompt, err := base64.StdEncoding.DecodeString(args[0])
	if err != nil {
		return err
	}
	seconds, err := strconv.Atoi(args[1])
	if err != nil || seconds < 1 || seconds > 3600 {
		return errors.New("invalid terminal wait duration")
	}
	h := windows.Handle(os.Stdin.Fd())
	var mode uint32
	if err = windows.GetConsoleMode(h, &mode); err != nil {
		return errors.New("terminal wait requires console stdin")
	}
	if err = windows.SetConsoleMode(h, mode&^(windows.ENABLE_PROCESSED_INPUT|windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_VIRTUAL_TERMINAL_INPUT)); err != nil {
		return err
	}
	defer windows.SetConsoleMode(h, mode)
	defer windows.FlushConsoleInputBuffer(h)
	fmt.Printf("\r\n[Magterm] %s\r\n输入后按 Enter 确认；Ctrl+C 取消。等待时间 %d 秒，倒计时见窗口标题。\r\n> ", prompt, seconds)
	deadline := time.Now().Add(time.Duration(seconds) * time.Second)
	last := -1
	var answer []uint16
	finish := func(state string) {
		fmt.Print("\x1b]0;Magterm - interactive terminal\x07\r\n")
		if state == "timed_out" {
			fmt.Println("[Magterm] 等待输入超时，终端保持打开。")
		}
		fmt.Println(TerminalWaitResult(args[2], state, string(utf16.Decode(answer))))
	}
	for {
		left := int(time.Until(deadline).Seconds() + 0.999)
		if !time.Now().Before(deadline) {
			answer = nil
			finish("timed_out")
			return nil
		}
		if left != last {
			fmt.Printf("\x1b]0;Magterm - 等待输入 %02d:%02d\x07", left/60, left%60)
			if left == 30 {
				fmt.Print("\r\n[Magterm] 剩余30秒，请尽快确认。\r\n> " + string(utf16.Decode(answer)))
			}
			last = left
		}
		// Wait on the actual console input buffer, not an external request queue.
		result, e := windows.WaitForSingleObject(h, 100)
		if e != nil {
			return e
		}
		if result != windows.WAIT_OBJECT_0 {
			continue
		}
		var rec consoleInputRecord
		var count uint32
		ok, _, e := readConsoleInputW.Call(uintptr(h), uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&count)))
		if ok == 0 {
			return e
		}
		if count == 0 || rec.Kind != 1 || rec.Down == 0 {
			continue
		}
		if rec.Char == 3 || (rec.Key == 67 && (rec.Control&0xC) != 0) {
			answer = nil
			finish("canceled")
			return nil
		}
		if rec.Key == 13 || rec.Char == 13 || rec.Char == 10 {
			finish("answered")
			return nil
		}
		if rec.Key == 8 || rec.Char == 8 {
			if len(answer) > 0 {
				answer = answer[:len(answer)-1]
				if len(answer) > 0 && answer[len(answer)-1] >= 0xD800 && answer[len(answer)-1] <= 0xDBFF {
					answer = answer[:len(answer)-1]
				}
				fmt.Print("\b \b")
			}
			continue
		}
		if rec.Char < 32 || rec.Char == 127 || len(answer) >= 4096 {
			continue
		}
		answer = append(answer, rec.Char)
		if rec.Char >= 0xD800 && rec.Char <= 0xDBFF {
			continue
		}
		if rec.Char >= 0xDC00 && rec.Char <= 0xDFFF && len(answer) > 1 {
			fmt.Print(string(utf16.Decode(answer[len(answer)-2:])))
		} else {
			fmt.Print(string(rune(rec.Char)))
		}
	}
}
