// Copyright 2026 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package nfsmount

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"sync"
)

// go-nfs v0.1.0 has three NFSv3 wire gaps that macOS clients expose:
//
//   - CREATE EXCLUSIVE always answers NFS3ERR_NOTSUPP before the filesystem
//     is called. Rewriting it to GUARDED preserves O_CREAT|O_EXCL semantics
//     (the server refuses an existing name) without touching the dependency.
//   - The SETATTR that macOS sends after CREATE EXCLUSIVE carries mode plus
//     initial timestamps. Times are immutable in a snapshot, so applying the
//     whole SETATTR would refuse the create; the transport drops the times
//     when other attributes are present, while a pure time update (touch -m)
//     still reaches Change and is refused.
//   - LINK and MKNOD parse the wrong argument layout and LINK's error reply
//     omits the post_op_attr that LINK3resfail requires, so macOS reports a
//     malformed RPC instead of EACCES. Answering those procedures in the
//     transport with a correctly shaped refusal keeps the snapshot format
//     honest about hard links and device nodes.
//
// These transformations are protocol-level and shared by every NFS client;
// the Linux FUSE transport never goes through this file.
const (
	rpcMsgCall  = 0
	rpcMsgReply = 1
	rpcAccepted = 0
	rpcSuccess  = 0

	nfsProgram = 100003
	nfsVersion = 3

	nfsProcSetattr = 2
	nfsProcCreate  = 8
	nfsProcMknod   = 11
	nfsProcLink    = 15

	createModeGuarded   = 1
	createModeExclusive = 2

	nfsStatusAccess = 13

	rpcAcceptHeadLen  = 4 + 4 + 4 + 4 + 4 + 4
	maxCompatRecord   = 16 << 20
	exclusiveCreate   = 8
	guardedSattrBytes = 7 * 4
)

type compatListener struct {
	net.Listener
}

func (l compatListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &compatConn{Conn: conn}, nil
}

// compatConn rewrites requests before go-nfs sees them and keeps every reply
// a complete RPC record so a synthesized refusal cannot interleave with a
// server reply that was split across writes.
type compatConn struct {
	net.Conn

	readLeft []byte

	writeMu  sync.Mutex
	writeBuf []byte
}

func (c *compatConn) Read(p []byte) (int, error) {
	for len(c.readLeft) == 0 {
		record, err := readRPCRecord(c.Conn)
		if err != nil {
			return 0, err
		}
		forward, reply := transformRequest(record)
		if reply != nil {
			if err := c.writeRecord(reply); err != nil {
				return 0, err
			}
			continue
		}
		c.readLeft = frameRecord(forward)
	}
	n := copy(p, c.readLeft)
	c.readLeft = c.readLeft[n:]
	return n, nil
}

func (c *compatConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.writeBuf = append(c.writeBuf, p...)
	if err := c.flushCompleteLocked(); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *compatConn) flushCompleteLocked() error {
	for len(c.writeBuf) >= 4 {
		pos := 0
		for {
			if len(c.writeBuf) < pos+4 {
				return nil
			}
			header := binary.BigEndian.Uint32(c.writeBuf[pos:])
			length := int(header & 0x7fffffff)
			if length > maxCompatRecord {
				return fmt.Errorf("nfsmount: rpc reply fragment too large: %d", length)
			}
			if len(c.writeBuf) < pos+4+length {
				return nil
			}
			pos += 4 + length
			if header&(1<<31) != 0 {
				break
			}
		}
		if err := writeFull(c.Conn, c.writeBuf[:pos]); err != nil {
			return err
		}
		c.writeBuf = c.writeBuf[pos:]
	}
	return nil
}

func (c *compatConn) writeRecord(msg []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return writeFull(c.Conn, frameRecord(msg))
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

func readRPCRecord(r io.Reader) ([]byte, error) {
	var record []byte
	for {
		var header [4]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			return nil, err
		}
		word := binary.BigEndian.Uint32(header[:])
		length := int(word & 0x7fffffff)
		if length > maxCompatRecord || len(record)+length > maxCompatRecord {
			return nil, fmt.Errorf("nfsmount: rpc record too large: %d", length)
		}
		start := len(record)
		record = append(record, make([]byte, length)...)
		if _, err := io.ReadFull(r, record[start:]); err != nil {
			return nil, err
		}
		if word&(1<<31) != 0 {
			return record, nil
		}
	}
}

func frameRecord(msg []byte) []byte {
	out := make([]byte, 4+len(msg))
	binary.BigEndian.PutUint32(out, uint32(len(msg))|1<<31)
	copy(out[4:], msg)
	return out
}

func be32(b []byte) uint32 { return binary.BigEndian.Uint32(b) }

func appendU32(b []byte, v uint32) []byte {
	return append(b, byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
}

// transformRequest returns either the request to forward or a complete reply
// to send directly when the transport refuses the procedure.
func transformRequest(msg []byte) (forward, reply []byte) {
	xid, prog, vers, proc, argsOff, ok := parseRPCCall(msg)
	if !ok || prog != nfsProgram || vers != nfsVersion {
		return msg, nil
	}
	switch proc {
	case nfsProcSetattr:
		if rewritten, ok := stripTimesFromAttributeUpdate(msg, argsOff); ok {
			return rewritten, nil
		}
	case nfsProcCreate:
		if rewritten, ok := rewriteExclusiveCreate(msg, argsOff); ok {
			return rewritten, nil
		}
	case nfsProcLink:
		return nil, refusalReply(xid, true)
	case nfsProcMknod:
		return nil, refusalReply(xid, false)
	}
	return msg, nil
}

func parseRPCCall(msg []byte) (xid, prog, vers, proc uint32, argsOff int, ok bool) {
	if len(msg) < 24 {
		return 0, 0, 0, 0, 0, false
	}
	if be32(msg[4:]) != rpcMsgCall || be32(msg[8:]) != 2 {
		return 0, 0, 0, 0, 0, false
	}
	xid = be32(msg[0:])
	prog = be32(msg[12:])
	vers = be32(msg[16:])
	proc = be32(msg[20:])
	off := 24
	off, ok = skipAuth(msg, off)
	if !ok {
		return 0, 0, 0, 0, 0, false
	}
	off, ok = skipAuth(msg, off)
	if !ok {
		return 0, 0, 0, 0, 0, false
	}
	return xid, prog, vers, proc, off, true
}

func skipAuth(msg []byte, off int) (int, bool) {
	if len(msg) < off+8 {
		return 0, false
	}
	length := uint64(be32(msg[off+4:]))
	off += 8
	padded := (length + 3) &^ 3
	if padded > uint64(len(msg)-off) {
		return 0, false
	}
	return off + int(padded), true
}

func skipOpaque(msg []byte, off int) (int, bool) {
	if len(msg) < off+4 {
		return 0, false
	}
	length := uint64(be32(msg[off:]))
	off += 4
	padded := (length + 3) &^ 3
	if padded > uint64(len(msg)-off) {
		return 0, false
	}
	return off + int(padded), true
}

// rewriteExclusiveCreate turns CREATE EXCLUSIVE into CREATE GUARDED with an
// empty sattr3. GUARDED already returns EXIST for an existing name, which is
// what O_CREAT|O_EXCL needs; a missing name is created with server defaults.
func rewriteExclusiveCreate(msg []byte, argsOff int) ([]byte, bool) {
	off, ok := skipOpaque(msg, argsOff) // directory file handle
	if !ok {
		return nil, false
	}
	off, ok = skipOpaque(msg, off) // filename
	if !ok {
		return nil, false
	}
	if len(msg) < off+4 {
		return nil, false
	}
	howOff := off
	if be32(msg[howOff:]) != createModeExclusive {
		return nil, false
	}
	if len(msg) != howOff+4+exclusiveCreate {
		return nil, false
	}
	out := make([]byte, 0, len(msg)+guardedSattrBytes-exclusiveCreate)
	out = append(out, msg[:howOff]...)
	out = appendU32(out, createModeGuarded)
	out = append(out, make([]byte, guardedSattrBytes)...)
	return out, true
}

// stripTimesFromAttributeUpdate removes atime/mtime from a SETATTR that also
// sets mode, owner, or size. macOS follows CREATE EXCLUSIVE with such a SETATTR
// to apply the mode and initial timestamps; the snapshot time is immutable, so
// keeping times would turn a successful create into EPERM. A SETATTR that only
// changes times (touch -m) is left alone and refused with PERM by Change.
func stripTimesFromAttributeUpdate(msg []byte, argsOff int) ([]byte, bool) {
	off, ok := skipOpaque(msg, argsOff) // object file handle
	if !ok {
		return nil, false
	}
	readBool := func() (bool, bool) {
		if len(msg) < off+4 {
			return false, false
		}
		v := be32(msg[off:]) != 0
		off += 4
		return v, true
	}
	hasMode, ok := readBool()
	if !ok {
		return nil, false
	}
	if hasMode {
		off += 4
	}
	hasUID, ok := readBool()
	if !ok {
		return nil, false
	}
	if hasUID {
		off += 4
	}
	hasGID, ok := readBool()
	if !ok {
		return nil, false
	}
	if hasGID {
		off += 4
	}
	hasSize, ok := readBool()
	if !ok {
		return nil, false
	}
	if hasSize {
		if len(msg) < off+8 {
			return nil, false
		}
		off += 8
	}
	atimePos := off
	if len(msg) < off+4 {
		return nil, false
	}
	atimeHow := be32(msg[off:])
	off += 4
	if atimeHow > 2 {
		return nil, false
	}
	if atimeHow == 2 {
		if len(msg) < off+8 {
			return nil, false
		}
		off += 8
	}
	if len(msg) < off+4 {
		return nil, false
	}
	mtimeHow := be32(msg[off:])
	off += 4
	if mtimeHow > 2 {
		return nil, false
	}
	if mtimeHow == 2 {
		if len(msg) < off+8 {
			return nil, false
		}
		off += 8
	}
	if !(hasMode || hasUID || hasGID || hasSize) || (atimeHow == 0 && mtimeHow == 0) {
		return nil, false
	}
	out := make([]byte, 0, len(msg))
	out = append(out, msg[:atimePos]...)
	out = append(out, 0, 0, 0, 0) // atime: DONT_CHANGE
	out = append(out, 0, 0, 0, 0) // mtime: DONT_CHANGE
	out = append(out, msg[off:]...)
	return out, true
}

func refusalReply(xid uint32, withFileAttrs bool) []byte {
	body := make([]byte, 0, 4+12)
	body = appendU32(body, nfsStatusAccess)
	if withFileAttrs {
		// LINK3resfail carries post_op_attr file_attributes before linkdir_wcc.
		body = appendU32(body, 0)
	}
	body = appendU32(body, 0) // wcc_data: no pre_op_attr
	body = appendU32(body, 0) // wcc_data: no post_op_attr
	out := make([]byte, 0, rpcAcceptHeadLen+len(body))
	out = appendU32(out, xid)
	out = appendU32(out, rpcMsgReply)
	out = appendU32(out, rpcAccepted)
	out = appendU32(out, 0) // AUTH_NONE flavor
	out = appendU32(out, 0) // AUTH_NONE length
	out = appendU32(out, rpcSuccess)
	out = append(out, body...)
	return out
}
