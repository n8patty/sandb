package sandb

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"sandb/internal/engine"
)

// Server exposes a sandb DB over the PostgreSQL v3 wire protocol (Simple Query),
// allowing psql and standard PostgreSQL TCP clients to connect concurrently.
type Server struct {
	db       *DB
	listener net.Listener
	wg       sync.WaitGroup
	closed   chan struct{}

	mu    sync.Mutex
	conns map[net.Conn]struct{}
}

// ListenAndServePG starts a PostgreSQL wire-protocol v3 TCP server on addr (e.g., ":5432").
func (db *DB) ListenAndServePG(addr string) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &Server{
		db:       db,
		listener: ln,
		closed:   make(chan struct{}),
		conns:    make(map[net.Conn]struct{}),
	}
	srv.wg.Add(1)
	go srv.acceptLoop()
	return srv, nil
}

func (s *Server) Addr() net.Addr {
	return s.listener.Addr()
}

// Close stops accepting connections, disconnects all clients (rolling back their open
// transactions) and waits for running queries to finish.
func (s *Server) Close() error {
	s.mu.Lock()
	select {
	case <-s.closed:
		s.mu.Unlock()
		return nil
	default:
		close(s.closed)
	}
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	err := s.listener.Close()
	s.wg.Wait()
	return err
}

func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			select {
			case <-s.closed:
				return
			default:
				// Typically out of file descriptors; do not spin until some are released.
				time.Sleep(10 * time.Millisecond)
				continue
			}
		}
		if !s.track(conn) {
			_ = conn.Close()
			return
		}
		s.wg.Add(1)
		go func(c net.Conn) {
			defer s.wg.Done()
			defer s.untrack(c)
			s.handleConn(c)
		}(conn)
	}
}

// track registers conn, or reports false if the server is already closed.
func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.closed:
		return false
	default:
		s.conns[conn] = struct{}{}
		return true
	}
}

func (s *Server) untrack(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
}

// exec runs query, turning a panic into an error so that one bad query cannot take down the
// server and every other client with it.
func (s *Server) exec(sess *engine.Session, query string) (res *engine.Result, err error) {
	defer func() {
		if p := recover(); p != nil {
			fmt.Fprintf(os.Stderr, "sandb: panic while executing a query: %v\n%s", p, debug.Stack())
			res, err = nil, fmt.Errorf("internal error: %v", p)
		}
	}()
	return s.db.eng.Exec(context.Background(), sess, query, nil)
}

func txStatus(sess *engine.Session) []byte {
	if sess.InTx() {
		return []byte{'T'}
	}
	return []byte{'I'}
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	sess := engine.NewSession()
	defer sess.Close(s.db.eng)

	br := bufio.NewReaderSize(conn, 16*1024)
	bw := bufio.NewWriterSize(conn, 16*1024)

	// Startup handshake (handle optional SSLRequest 80877103 first)
	for {
		var lenBuf [4]byte
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return
		}
		msgLen := int(binary.BigEndian.Uint32(lenBuf[:]))
		if msgLen < 8 || msgLen > 1024*1024 {
			return
		}
		body := make([]byte, msgLen-4)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
		code := binary.BigEndian.Uint32(body[0:4])
		if code == 80877103 { // SSLRequest
			_ = bw.WriteByte('N') // No SSL
			if err := bw.Flush(); err != nil {
				return
			}
			continue
		}
		if code == 196608 { // Protocol 3.0 StartupMessage
			break
		}
		return
	}

	// Send AuthenticationOk + ParameterStatus + ReadyForQuery
	writePGMsg(bw, 'R', []byte{0, 0, 0, 0})
	writePGParamStatus(bw, "server_version", "16.0 (sandb)")
	writePGParamStatus(bw, "client_encoding", "UTF8")
	writePGMsg(bw, 'Z', []byte{'I'})
	if err := bw.Flush(); err != nil {
		return
	}

	// Command loop
	skipToSync := false
	for {
		msgType, err := br.ReadByte()
		if err != nil {
			return
		}
		var lenBuf [4]byte
		if _, err := io.ReadFull(br, lenBuf[:]); err != nil {
			return
		}
		msgLen := int(binary.BigEndian.Uint32(lenBuf[:]))
		if msgLen < 4 || msgLen > 64*1024*1024 {
			return
		}
		payload := make([]byte, msgLen-4)
		if len(payload) > 0 {
			if _, err := io.ReadFull(br, payload); err != nil {
				return
			}
		}

		switch msgType {
		case 'X': // Terminate
			return
		case 'Q': // Simple Query
			query := strings.TrimRight(string(payload), "\x00")
			query = strings.TrimSpace(query)
			if query == "" {
				writePGMsg(bw, 'I', nil)
			} else {
				res, err := s.exec(sess, query)
				if err != nil {
					writePGError(bw, err.Error())
				} else {
					writePGResult(bw, res)
				}
			}
			writePGMsg(bw, 'Z', txStatus(sess))
			if err := bw.Flush(); err != nil {
				return
			}
		case 'S': // Sync ends a failed extended-query sequence
			skipToSync = false
			writePGMsg(bw, 'Z', txStatus(sess))
			if err := bw.Flush(); err != nil {
				return
			}
		default:
			// The extended protocol is not supported. Report that once, then ignore messages up
			// to Sync as the protocol requires, so that the client stays in step.
			if skipToSync {
				continue
			}
			skipToSync = true
			writePGError(bw, fmt.Sprintf("unsupported message type %q", msgType))
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}
}

func writePGMsg(w *bufio.Writer, typ byte, payload []byte) {
	_ = w.WriteByte(typ)
	var lb [4]byte
	binary.BigEndian.PutUint32(lb[:], uint32(4+len(payload)))
	_, _ = w.Write(lb[:])
	if len(payload) > 0 {
		_, _ = w.Write(payload)
	}
}

func writePGParamStatus(w *bufio.Writer, k, v string) {
	buf := make([]byte, 0, len(k)+len(v)+2)
	buf = append(buf, k...)
	buf = append(buf, 0)
	buf = append(buf, v...)
	buf = append(buf, 0)
	writePGMsg(w, 'S', buf)
}

func writePGError(w *bufio.Writer, msg string) {
	buf := make([]byte, 0, len(msg)+32)
	buf = append(buf, 'S')
	buf = append(buf, "ERROR"...)
	buf = append(buf, 0)
	buf = append(buf, 'C')
	buf = append(buf, "42000"...)
	buf = append(buf, 0)
	buf = append(buf, 'M')
	buf = append(buf, msg...)
	buf = append(buf, 0, 0)
	writePGMsg(w, 'E', buf)
}

func writePGResult(w *bufio.Writer, res *engine.Result) {
	if len(res.Columns) > 0 {
		// RowDescription ('T')
		var desc []byte
		var u2 [2]byte
		var u4 [4]byte
		binary.BigEndian.PutUint16(u2[:], uint16(len(res.Columns)))
		desc = append(desc, u2[:]...)
		for _, col := range res.Columns {
			desc = append(desc, col...)
			desc = append(desc, 0)
			// tableOID(4), attrNum(2), typeOID(4 = 25 text), typeSize(2 = -1), typeMod(4 = -1), format(2 = 0 text)
			desc = append(desc, 0, 0, 0, 0, 0, 0)
			binary.BigEndian.PutUint32(u4[:], 25)
			desc = append(desc, u4[:]...)
			desc = append(desc, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0, 0)
		}
		writePGMsg(w, 'T', desc)

		// DataRow ('D')
		for _, row := range res.Rows {
			var dr []byte
			binary.BigEndian.PutUint16(u2[:], uint16(len(res.Columns)))
			dr = append(dr, u2[:]...)
			for i := range res.Columns {
				if i >= len(row) || row[i].IsNull() {
					dr = append(dr, 0xFF, 0xFF, 0xFF, 0xFF) // -1 = NULL
				} else {
					s := row[i].String()
					binary.BigEndian.PutUint32(u4[:], uint32(len(s)))
					dr = append(dr, u4[:]...)
					dr = append(dr, s...)
				}
			}
			writePGMsg(w, 'D', dr)
		}
	}

	tag := res.CommandTag
	if tag == "" {
		tag = "OK"
	}
	writePGMsg(w, 'C', append([]byte(tag), 0))
}
