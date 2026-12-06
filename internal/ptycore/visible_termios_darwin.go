package ptycore

import "golang.org/x/sys/unix"

const termiosGet = unix.TIOCGETA
const termiosSet = unix.TIOCSETA
