// Copyright (c) 2026 IoTeX Foundation
// This source code is provided 'as is' and no warranties are given as to title or non-infringement, merchantability
// or fitness for purpose and, to the extent permitted by law, all liability for your use of the code is disclaimed.
// This source code is governed by Apache License 2.0 that can be found in the LICENSE file.

package subnet

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"
)

const (
	maxSidecarConns       = 16
	sidecarConnIOTimeout  = 30 * time.Second
)

// SidecarRequest / SidecarResponse define the lightweight line-delimited JSON-RPC
// protocol over a Unix domain socket between an IoTeX RollDPoS Subnet node and an
// isolated external researcher's PQ consensus crypto sidecar process.
type SidecarRequest struct {
	ID     uint64          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type SidecarResponse struct {
	ID     uint64          `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type signVoteParams struct {
	ValIdx uint16           `json:"valIdx"`
	Header CheckpointHeader `json:"header"`
}

type aggregateQCParams struct {
	Header CheckpointHeader  `json:"header"`
	Votes  map[uint16][]byte `json:"votes"`
}

type verifyQCParams struct {
	Header  CheckpointHeader `json:"header"`
	QCBytes []byte           `json:"qcBytes"`
}

type verifyQCResult struct {
	Valid   bool   `json:"valid"`
	GasUsed uint64 `json:"gasUsed"`
}

// SidecarServer hosts a ConsensusCryptoPlugin over a Unix domain socket so the
// node never links untrusted third-party cryptography in-process.
type SidecarServer struct {
	plugin   ConsensusCryptoPlugin
	keys     CommitteeKeys
	listener net.Listener
	mu       sync.Mutex
	closed   bool
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
}

// StartSidecarServer binds a Unix domain socket at sockPath (mode 0600) and serves plugin RPCs.
// Refuses to unlink an existing non-socket path to prevent accidental deletion of arbitrary files.
func StartSidecarServer(sockPath string, plugin ConsensusCryptoPlugin, keys CommitteeKeys) (*SidecarServer, error) {
	if fi, err := os.Lstat(sockPath); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to unlink non-socket path %s", sockPath)
		}
		if err := os.Remove(sockPath); err != nil {
			return nil, fmt.Errorf("remove stale socket %s: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("lstat %s: %w", sockPath, err)
	}
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen unix %s: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod 0600 %s: %w", sockPath, err)
	}
	s := &SidecarServer{
		plugin:   plugin,
		keys:     keys,
		listener: ln,
		conns:    make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

func (s *SidecarServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed || len(s.conns) >= maxSidecarConns {
			s.mu.Unlock()
			_ = conn.Close()
			if s.closed {
				return
			}
			continue
		}
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.handleConn(c)
		}(conn)
	}
}

func (s *SidecarServer) handleConn(c net.Conn) {
	scanner := bufio.NewScanner(c)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(c)
	for {
		_ = c.SetReadDeadline(time.Now().Add(sidecarConnIOTimeout))
		if !scanner.Scan() {
			return
		}
		var req SidecarRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = c.SetWriteDeadline(time.Now().Add(sidecarConnIOTimeout))
			_ = enc.Encode(SidecarResponse{Error: "malformed json: " + err.Error()})
			continue
		}
		resp := s.dispatch(req)
		_ = c.SetWriteDeadline(time.Now().Add(sidecarConnIOTimeout))
		if err := enc.Encode(resp); err != nil {
			return
		}
	}
}

func (s *SidecarServer) dispatch(req SidecarRequest) SidecarResponse {
	mkOK := func(v any) SidecarResponse {
		b, err := json.Marshal(v)
		if err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		return SidecarResponse{ID: req.ID, Result: b}
	}
	switch req.Method {
	case "bunkernet_info":
		return mkOK(s.plugin.Info())
	case "bunkernet_signVote":
		var p signVoteParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		if int(p.ValIdx) >= len(s.keys.ValidatorKeys) {
			return SidecarResponse{ID: req.ID, Error: "validator index out of range"}
		}
		sig, err := s.plugin.SignVote(p.ValIdx, p.Header, s.keys.ValidatorKeys[p.ValIdx])
		if err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		return mkOK(sig)
	case "bunkernet_aggregateQC":
		var p aggregateQCParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		qc, err := s.plugin.AggregateQC(p.Header, p.Votes, s.keys.AggregatorKey)
		if err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		return mkOK(qc)
	case "bunkernet_verifyQC":
		var p verifyQCParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		valid, gasUsed, err := s.plugin.VerifyQC(p.Header, p.QCBytes)
		if err != nil {
			return SidecarResponse{ID: req.ID, Error: err.Error()}
		}
		return mkOK(verifyQCResult{Valid: valid, GasUsed: gasUsed})
	default:
		return SidecarResponse{ID: req.ID, Error: "unknown method: " + req.Method}
	}
}

func (s *SidecarServer) Close() error {
	s.mu.Lock()
	s.closed = true
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	err := s.listener.Close()
	s.wg.Wait()
	return err
}

// SidecarClient talks to an isolated ConsensusCryptoPlugin over a Unix socket.
type SidecarClient struct {
	sockPath string
	mu       sync.Mutex
	nextID   uint64
}

func DialSidecar(sockPath string) *SidecarClient {
	return &SidecarClient{sockPath: sockPath}
}

func (c *SidecarClient) call(ctx context.Context, method string, params any, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.sockPath)
	if err != nil {
		return err
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopCancel := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	defer stopCancel()

	var rawParams json.RawMessage
	if params != nil {
		rawParams, err = json.Marshal(params)
		if err != nil {
			return err
		}
	}
	reqBytes, err := json.Marshal(SidecarRequest{ID: id, Method: method, Params: rawParams})
	if err != nil {
		return err
	}
	reqBytes = append(reqBytes, '\n')
	if _, err := conn.Write(reqBytes); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := scanner.Err(); err != nil {
			return err
		}
		return errors.New("sidecar closed connection")
	}
	var resp SidecarResponse
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		return err
	}
	if resp.Error != "" {
		return errors.New(resp.Error)
	}
	if out != nil {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

func (c *SidecarClient) Info(ctx context.Context) (PluginInfo, error) {
	var info PluginInfo
	err := c.call(ctx, "bunkernet_info", nil, &info)
	return info, err
}

func (c *SidecarClient) SignVote(ctx context.Context, valIdx uint16, hdr CheckpointHeader) ([]byte, error) {
	var sig []byte
	err := c.call(ctx, "bunkernet_signVote", signVoteParams{ValIdx: valIdx, Header: hdr}, &sig)
	return sig, err
}

func (c *SidecarClient) AggregateQC(ctx context.Context, hdr CheckpointHeader, votes map[uint16][]byte) ([]byte, error) {
	var qc []byte
	err := c.call(ctx, "bunkernet_aggregateQC", aggregateQCParams{Header: hdr, Votes: votes}, &qc)
	return qc, err
}

func (c *SidecarClient) VerifyQC(ctx context.Context, hdr CheckpointHeader, qcBytes []byte) (bool, uint64, error) {
	var res verifyQCResult
	err := c.call(ctx, "bunkernet_verifyQC", verifyQCParams{Header: hdr, QCBytes: qcBytes}, &res)
	return res.Valid, res.GasUsed, err
}
