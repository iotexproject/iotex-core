// Copyright (c) 2019 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package testutil

import (
	"math/rand"
	"net"
	"strconv"
	"sync"
	"time"
)

// The range ends below the kernel's ephemeral port range (Linux 32768-60999,
// macOS 49152-65535). A port inside that range can be taken as the local port
// of an outgoing connection between RandomPort and the server binding it,
// and the server then fails with "address already in use".
const (
	minRandomPort = 20000
	maxRandomPort = 32768
)

var (
	randomPortMu       sync.Mutex
	nextRandomPort     = rand.New(rand.NewSource(time.Now().UnixNano())).Intn(maxRandomPort-minRandomPort) + minRandomPort
	claimedRandomPorts = make(map[int]struct{})
)

// checkPortIsInUse reports whether port cannot be bound. Binding, unlike
// dialing, also detects a port held by a socket that is not listening, such as
// the local end of a connection.
func checkPortIsInUse(port int) bool {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return true
	}
	l.Close()
	return false
}

// RandomPort returns an available port number between 20000 and 32767. Ports
// already handed out in this process are skipped even if their server has not
// started listening yet.
func RandomPort() int {
	randomPortMu.Lock()
	defer randomPortMu.Unlock()

	for range maxRandomPort - minRandomPort {
		port := nextRandomPort
		nextRandomPort++
		if nextRandomPort == maxRandomPort {
			nextRandomPort = minRandomPort
		}
		if _, claimed := claimedRandomPorts[port]; claimed {
			continue
		}
		if checkPortIsInUse(port) {
			continue
		}
		claimedRandomPorts[port] = struct{}{}
		return port
	}
	panic("no available test port between 20000 and 32767")
}
