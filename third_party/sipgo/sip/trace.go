package sip

import "sync"

// MessageTraceHook observes SIP messages at the transport boundary. Inbound
// messages are observed before transaction handling; outbound messages before
// they are written to the connection. TLS/WSS messages are already decrypted.
type MessageTraceHook func(msg Message, inbound bool, network, source, destination string)

var (
	traceMu   sync.RWMutex
	traceFunc MessageTraceHook
)

// SetMessageTraceHook installs a process-wide SIP trace observer. MCS is a
// single-UA server; the hook must not block.
func SetMessageTraceHook(f MessageTraceHook) {
	traceMu.Lock()
	traceFunc = f
	traceMu.Unlock()
}

func traceMessage(msg Message, inbound bool, network string) {
	traceMu.RLock()
	f := traceFunc
	traceMu.RUnlock()
	if f == nil || msg == nil {
		return
	}
	if network == "" {
		network = msg.Transport()
	}
	f(msg, inbound, network, msg.Source(), msg.Destination())
}
