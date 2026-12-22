package relay

import (
	"context"
	"net"
	"sync/atomic"
	"time"
)

var relayMonoEpoch = time.Now()

func relayMonoNanos() int64 {
	return int64(time.Since(relayMonoEpoch))
}

type controlWatchdogConfig struct {
	pingInterval    time.Duration
	pongTimeout     time.Duration
	wakePongTimeout time.Duration
	checkInterval   time.Duration
	wakeJump        time.Duration
	wallNow         func() time.Time
}

func defaultControlWatchdogConfig() controlWatchdogConfig {
	return controlWatchdogConfig{
		pingInterval:    12 * time.Second,
		pongTimeout:     6 * time.Second,
		wakePongTimeout: 2500 * time.Millisecond,
		checkInterval:   2 * time.Second,
		wakeJump:        6 * time.Second,
		wallNow:         func() time.Time { return time.Now().Round(0) },
	}
}

func (c controlWatchdogConfig) readDeadline() time.Duration {
	return c.pingInterval + c.pongTimeout + 8*time.Second
}

type controlWatchdog struct {
	lastInboundMono atomic.Int64
	fastReconnect   atomic.Bool
}

func startControlWatchdog(
	ctx context.Context,
	done <-chan struct{},
	conn net.Conn,
	cfg controlWatchdogConfig,
	onWakeSignal <-chan struct{},
	sendPing func() error,
	sendBye func(),
) *controlWatchdog {
	if cfg.pingInterval <= 0 {
		cfg = defaultControlWatchdogConfig()
	}
	if cfg.wallNow == nil {
		cfg.wallNow = func() time.Time { return time.Now().Round(0) }
	}
	w := &controlWatchdog{}
	nowMono := relayMonoNanos()
	w.lastInboundMono.Store(nowMono)

	go func() {
		checkTicker := time.NewTicker(cfg.checkInterval)
		defer checkTicker.Stop()

		prevMono := time.Now()
		prevWall := cfg.wallNow()
		lastPingSent := nowMono
		var awaitingPong bool
		var urgentWake bool
		var pingDeadlineMono int64

		firePing := func(urgent bool) bool {
			sentAt := relayMonoNanos()
			if err := sendPing(); err != nil {
				w.fastReconnect.Store(true)
				_ = conn.Close()
				return false
			}
			lastPingSent = sentAt
			if !awaitingPong || urgent {
				awaitingPong = true
				urgentWake = urgent
				timeout := cfg.pongTimeout
				if urgent && cfg.wakePongTimeout > 0 && cfg.wakePongTimeout < timeout {
					timeout = cfg.wakePongTimeout
				}
				pingDeadlineMono = sentAt + int64(timeout)
			}
			return true
		}

		for {
			select {
			case <-ctx.Done():
				if sendBye != nil {
					sendBye()
				}
				_ = conn.Close()
				return
			case <-done:
				return
			case <-onWakeSignal:
				if !firePing(true) {
					return
				}
			case <-checkTicker.C:
				curTime := time.Now()
				curWall := cfg.wallNow()
				monoDelta := curTime.Sub(prevMono)
				wallDelta := curWall.Sub(prevWall)
				prevMono = curTime
				prevWall = curWall

				curMono := relayMonoNanos()
				inbound := w.lastInboundMono.Load()
				if awaitingPong && inbound >= lastPingSent {
					awaitingPong = false
					urgentWake = false
				}

				wokeFromSleep := (wallDelta-monoDelta) >= cfg.wakeJump || monoDelta >= (cfg.checkInterval+cfg.wakeJump)
				if wokeFromSleep {
					if !firePing(true) {
						return
					}
					continue
				}

				if awaitingPong && curMono >= pingDeadlineMono {
					if inbound < lastPingSent {
						w.fastReconnect.Store(true)
						_ = conn.Close()
						return
					}
					awaitingPong = false
					urgentWake = false
				}

				_ = urgentWake
				if !awaitingPong && curMono-lastPingSent >= int64(cfg.pingInterval) {
					if !firePing(false) {
						return
					}
				}
			}
		}
	}()
	return w
}

func (w *controlWatchdog) TouchInbound() {
	if w != nil {
		w.lastInboundMono.Store(relayMonoNanos())
	}
}

func (w *controlWatchdog) FastReconnect() bool {
	return w != nil && w.fastReconnect.Load()
}
