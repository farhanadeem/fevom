package fido

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"

	"fev/proto/hidfwd"
)

type Key interface {
	Info() hidfwd.Info
	Send(report []byte) error
	Recv(ctx context.Context) ([]byte, error)
	Close() error
}

const (
	cmdPing      = 0x01
	cmdMsg       = 0x03
	cmdInit      = 0x06
	cmdWink      = 0x08
	cmdCBOR      = 0x10
	cmdCancel    = 0x11
	cmdKeepalive = 0x3b
	cmdError     = 0x3f

	errInvalidCmd = 0x01
	errInvalidLen = 0x03
	errInvalidSeq = 0x04
	errChannel    = 0x0b

	ctapOK             = 0x00
	ctapInvalidCmd     = 0x01
	ctapInvalidCBOR    = 0x12
	ctapMissingParam   = 0x14
	ctapUnsupportedAlg = 0x26
	ctapNoCredentials  = 0x2e

	reportLen = 64
	broadcast = 0xffffffff
)

type SoftKey struct {
	out  chan []byte
	mu   sync.Mutex
	next uint32
	cid  uint32
	cmd  byte
	want int
	seq  byte
	msg  []byte
	keys map[string]any
	rps  map[string][32]byte
	sign uint32
	done chan struct{}
	once sync.Once
}

var aaguid = []byte("fev software key")

func NewSoftKey() *SoftKey {
	return &SoftKey{out: make(chan []byte, 64), next: 1, keys: map[string]any{}, rps: map[string][32]byte{}, done: make(chan struct{})}
}

func (k *SoftKey) Info() hidfwd.Info {
	return hidfwd.Info{Name: "fev software key", Vendor: 0x1209, Product: 0x000f, Version: 1, Descriptor: hidfwd.FIDODescriptor}
}

func (k *SoftKey) Close() error {
	k.once.Do(func() { close(k.done) })
	return nil
}

func (k *SoftKey) Recv(ctx context.Context) ([]byte, error) {
	select {
	case r := <-k.out:
		return r, nil
	case <-k.done:
		return nil, errors.New("fido: the key is gone")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (k *SoftKey) reply(cid uint32, cmd byte, data []byte) {
	p := make([]byte, reportLen)
	binary.BigEndian.PutUint32(p, cid)
	p[4] = cmd | 0x80
	binary.BigEndian.PutUint16(p[5:], uint16(len(data)))
	n := copy(p[7:], data)
	k.out <- p
	for seq := byte(0); n < len(data); seq++ {
		p = make([]byte, reportLen)
		binary.BigEndian.PutUint32(p, cid)
		p[4] = seq
		n += copy(p[5:], data[n:])
		k.out <- p
	}
}

func (k *SoftKey) Send(r []byte) error {
	if len(r) == reportLen+1 && r[0] == 0 {
		r = r[1:]
	}
	if len(r) != reportLen {
		return errors.New("fido: a report is 64 bytes")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	cid := binary.BigEndian.Uint32(r)
	if r[4]&0x80 != 0 {
		if r[4]&0x7f == cmdCancel {
			return nil
		}
		k.cid, k.cmd, k.want, k.seq = cid, r[4]&0x7f, int(binary.BigEndian.Uint16(r[5:])), 0
		if k.want > 7609 {
			k.reply(cid, cmdError, []byte{errInvalidLen})
			k.want = -1
			return nil
		}
		k.msg = append([]byte(nil), r[7:7+min(57, k.want)]...)
	} else {
		if cid != k.cid || k.want < 0 || r[4] != k.seq {
			k.reply(cid, cmdError, []byte{errInvalidSeq})
			return nil
		}
		k.seq++
		k.msg = append(k.msg, r[5:5+min(59, k.want-len(k.msg))]...)
	}
	if k.want < 0 || len(k.msg) < k.want {
		return nil
	}
	k.want = -1
	k.handle(cid, k.cmd, k.msg)
	return nil
}

func (k *SoftKey) handle(cid uint32, cmd byte, msg []byte) {
	switch cmd {
	case cmdInit:
		if len(msg) != 8 {
			k.reply(cid, cmdError, []byte{errInvalidLen})
			return
		}
		ch := cid
		if cid == broadcast {
			ch = k.next
			k.next++
		}
		r := append(append([]byte(nil), msg...), byte(ch>>24), byte(ch>>16), byte(ch>>8), byte(ch))
		r = append(r, 2, 1, 0, 0, 0x04|0x08)
		k.reply(cid, cmdInit, r)
	case cmdPing:
		k.reply(cid, cmdPing, msg)
	case cmdWink:
		k.reply(cid, cmdWink, nil)
	case cmdCBOR:
		if cid == broadcast {
			k.reply(cid, cmdError, []byte{errChannel})
			return
		}
		k.reply(cid, cmdCBOR, k.ctap(msg))
	default:
		k.reply(cid, cmdError, []byte{errInvalidCmd})
	}
}

func (k *SoftKey) ctap(msg []byte) []byte {
	if len(msg) == 0 {
		return []byte{ctapInvalidCBOR}
	}
	var req map[any]any
	if len(msg) > 1 {
		v, _, err := decode(msg[1:])
		m, ok := v.(map[any]any)
		if err != nil || !ok {
			return []byte{ctapInvalidCBOR}
		}
		req = m
	}
	switch msg[0] {
	case 0x04:
		return encode([]byte{ctapOK}, map[int]any{
			1: []any{"FIDO_2_0"},
			3: aaguid,
			4: map[string]any{"rk": false, "up": true, "plat": false},
			5: 1200,
			10: []any{
				map[string]any{"alg": -8, "type": "public-key"},
				map[string]any{"alg": -7, "type": "public-key"},
			},
		})
	case 0x01:
		return k.makeCredential(req)
	case 0x02:
		return k.getAssertion(req)
	case 0x07:
		k.keys = map[string]any{}
		return []byte{ctapOK}
	case 0x0b:
		return []byte{ctapOK}
	}
	return []byte{ctapInvalidCmd}
}

func (k *SoftKey) authData(rpHash [32]byte, flags byte, att []byte) []byte {
	k.sign++
	b := append(rpHash[:], flags)
	b = binary.BigEndian.AppendUint32(b, k.sign)
	return append(b, att...)
}

func (k *SoftKey) makeCredential(req map[any]any) []byte {
	cdh, _ := req[int64(1)].([]byte)
	rp, _ := req[int64(2)].(map[any]any)
	params, _ := req[int64(4)].([]any)
	rpID, _ := rp["id"].(string)
	if len(cdh) == 0 || rpID == "" || len(params) == 0 {
		return []byte{ctapMissingParam}
	}
	alg := int64(0)
	for _, p := range params {
		if m, ok := p.(map[any]any); ok {
			if a, _ := m["alg"].(int64); a == -8 || a == -7 {
				alg = a
				break
			}
		}
	}
	if alg == 0 {
		return []byte{ctapUnsupportedAlg}
	}
	id := make([]byte, 32)
	rand.Read(id)
	var cose []byte
	if alg == -8 {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		k.keys[string(id)] = priv
		cose = encode(nil, map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(pub)})
	} else {
		priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		k.keys[string(id)] = priv
		pb, _ := priv.PublicKey.ECDH()
		raw := pb.Bytes()
		cose = encode(nil, map[int]any{1: 2, 3: -7, -1: 1, -2: raw[1:33], -3: raw[33:65]})
	}
	h := sha256.Sum256([]byte(rpID))
	k.rps[string(id)] = h
	att := append(append([]byte(nil), aaguid...), byte(len(id)>>8), byte(len(id)))
	att = append(append(att, id...), cose...)
	ad := k.authData(h, 0x01|0x40, att)
	sig := k.signWith(k.keys[string(id)], append(append([]byte(nil), ad...), cdh...))
	return encode([]byte{ctapOK}, map[int]any{1: "packed", 2: ad, 3: map[string]any{"alg": int(alg), "sig": sig}})
}

func (k *SoftKey) signWith(key any, msg []byte) []byte {
	switch key := key.(type) {
	case ed25519.PrivateKey:
		return ed25519.Sign(key, msg)
	case *ecdsa.PrivateKey:
		d := sha256.Sum256(msg)
		s, _ := ecdsa.SignASN1(rand.Reader, key, d[:])
		return s
	}
	return nil
}

func (k *SoftKey) getAssertion(req map[any]any) []byte {
	rpID, _ := req[int64(1)].(string)
	cdh, _ := req[int64(2)].([]byte)
	allow, _ := req[int64(3)].([]any)
	if rpID == "" || len(cdh) == 0 {
		return []byte{ctapMissingParam}
	}
	h := sha256.Sum256([]byte(rpID))
	for _, a := range allow {
		m, _ := a.(map[any]any)
		id, _ := m["id"].([]byte)
		key, ok := k.keys[string(id)]
		if !ok || k.rps[string(id)] != h {
			continue
		}
		ad := k.authData(h, 0x01, nil)
		sig := k.signWith(key, append(append([]byte(nil), ad...), cdh...))
		return encode([]byte{ctapOK}, map[int]any{1: map[string]any{"id": id, "type": "public-key"}, 2: ad, 3: sig})
	}
	return []byte{ctapNoCredentials}
}
