package conn

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/mlkem"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"

	"github.com/oasisprotocol/curve25519-voi/primitives/merlin"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/nacl/box"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

var errAEAD = errors.New("decoding failed")
var errDH = errors.New("DH secret failure")

// 4 + 1024 == 1028 total frame size
const (
	dataSizeLen  = 4
	dataSizeMax  = 1024
	frameSize    = dataSizeLen + dataSizeMax
	aeadOverhead = chacha20poly1305.Overhead
	// maxPrefaceSize holds an X25519 key and an ML-KEM-768 key or ciphertext.
	maxPrefaceSize = 2048
	aeadNonceSize  = chacha20poly1305.NonceSize

	labelEphemeralLowerPublicKey = "EPHEMERAL_LOWER_PUBLIC_KEY"
	labelEphemeralUpperPublicKey = "EPHEMERAL_UPPER_PUBLIC_KEY"
	labelDHSecret                = "DH_SECRET"
	labelKEMKey                  = "ML_KEM_KEY"
	labelKEMCiphertext           = "ML_KEM_CIPHERTEXT"
	labelKEMSecret               = "ML_KEM_SECRET"
	labelSecretConnectionMac     = "SECRET_CONNECTION_MAC"
)

type asyncMutex[T any] struct {
	mu chan struct{}
	v  T
}

func newAsyncMutex[T any](v T) asyncMutex[T] {
	return asyncMutex[T]{make(chan struct{}, 1), v}
}

func (m *asyncMutex[T]) Lock(ctx context.Context, yield func(T) error) error {
	if err := utils.Send(ctx, m.mu, struct{}{}); err != nil {
		return err
	}
	defer func() { <-m.mu }()
	return yield(m.v)
}

var secretConnKeyAndChallengeGen = []byte("TENDERMINT_SECRET_CONNECTION_KEY_AND_CHALLENGE_GEN")

type sendState struct {
	cipher cipher.AEAD
	frame  []byte
	data   []byte
	nonce  uint64
}

type recvState struct {
	cipher cipher.AEAD
	frame  []byte
	data   []byte
	nonce  uint64
}

func newSendState(cipher cipher.AEAD) *sendState {
	frame := make([]byte, frameSize)
	return &sendState{
		cipher: cipher,
		frame:  frame,
		data:   frame[dataSizeLen:dataSizeLen],
	}
}

func newRecvState(cipher cipher.AEAD) *recvState {
	return &recvState{
		cipher: cipher,
		frame:  make([]byte, frameSize),
	}
}

var _ Conn = (*SecretConnection)(nil)

// Challenge is the shared 32-byte authentication challenge of a secret connection.
type Challenge = atypes.SessionKey

// SecretConnection implements Conn.
// It is an implementation of the STS protocol.
// See https://github.com/tendermint/tendermint/blob/0.1/docs/sts-final.pdf for
// details on the protocol.
//
// Consumers of the SecretConnection are responsible for authenticating
// the remote peer's pubkey against known information, like a nodeID.
// Otherwise they are vulnerable to MITM.
// (TODO(ismail): see also https://github.com/tendermint/tendermint/issues/3010)
type SecretConnection struct {
	conn      Conn
	challenge Challenge
	recvState asyncMutex[*recvState]
	sendState asyncMutex[*sendState]
}

func (sc *SecretConnection) Challenge() Challenge { return sc.challenge }

// kemHalf is one side's part of the ML-KEM exchange: the key it sent, and the ciphertext and secret that the
// other side encapsulated to it.
type kemHalf struct {
	key, ciphertext, secret []byte
}

// newSecretConnection derives the session from the X25519 exchange of loc and rem, and the ML-KEM exchange
// to each side. An eavesdropper has to break both.
func newSecretConnection(conn Conn, loc ephSecret, rem ephPublic, toLoc, toRem kemHalf) (*SecretConnection, error) {
	pubs := utils.Slice(loc.public, rem)
	if bytes.Compare(pubs[0][:], pubs[1][:]) > 0 {
		pubs[0], pubs[1] = pubs[1], pubs[0]
	}
	kems := utils.Slice(toLoc, toRem)
	if loc.public != pubs[0] {
		kems[0], kems[1] = kems[1], kems[0]
	}
	transcript := merlin.NewTranscript("TENDERMINT_SECRET_CONNECTION_TRANSCRIPT_HASH")
	transcript.AppendMessage(labelEphemeralLowerPublicKey, pubs[0][:])
	transcript.AppendMessage(labelEphemeralUpperPublicKey, pubs[1][:])
	dh, err := loc.DhSecret(rem)
	if err != nil {
		return nil, err
	}
	transcript.AppendMessage(labelDHSecret, dh[:])
	secrets := bytes.Clone(dh[:])
	for _, kem := range kems {
		transcript.AppendMessage(labelKEMKey, kem.key)
		transcript.AppendMessage(labelKEMCiphertext, kem.ciphertext)
		transcript.AppendMessage(labelKEMSecret, kem.secret)
		secrets = append(secrets, kem.secret...)
	}
	var challenge Challenge
	transcript.ExtractBytes(challenge[:], labelSecretConnectionMac)

	// Generate the secret used for receiving, sending, challenge via HKDF-SHA2
	// on the transcript state (which itself also uses HKDF-SHA2 to derive a key
	// from the dhSecret).
	aead := deriveAeadSecrets(secrets, loc.public == pubs[0])
	return &SecretConnection{
		conn:      conn,
		challenge: challenge,
		recvState: newAsyncMutex(newRecvState(aead.recv.Cipher())),
		sendState: newAsyncMutex(newSendState(aead.send.Cipher())),
	}, nil
}

// MakeSecretConnection performs handshake and returns an encrypted SecretConnection.
// To authenticate the secret connection, you need to sign the Challenge() and exchange the signatures
// with the peer. See docs/sts-final.pdf for more information.
func MakeSecretConnection(ctx context.Context, conn Conn) (*SecretConnection, error) {
	// Write local ephemeral pubkey and receive one too.
	// NOTE: every 32-byte string is accepted as a Curve25519 public key (see
	// DJB's Curve25519 paper: http://cr.yp.to/ecdh/curve25519-20060209.pdf)
	sc, err := func() (*SecretConnection, error) {
		// Generate ephemeral keys for perfect forward secrecy.
		loc := genEphKey()
		locKEM, err := mlkem.GenerateKey768()
		if err != nil {
			return nil, fmt.Errorf("mlkem.GenerateKey768(): %w", err)
		}
		locKEMKey := locKEM.EncapsulationKey().Bytes()
		prefaceMsg, err := exchangePlain(ctx, conn, &pb.Preface{StsPublicKey: loc.public[:], MlKemKey: locKEMKey})
		if err != nil {
			return nil, err
		}
		if len(prefaceMsg.StsPublicKey) != len(ephPublic{}) {
			return nil, errors.New("bad ephemeral key size")
		}
		remKEM, err := mlkem.NewEncapsulationKey768(prefaceMsg.MlKemKey)
		if err != nil {
			return nil, fmt.Errorf("peer's ML-KEM key: %w", err)
		}
		toRem := kemHalf{key: prefaceMsg.MlKemKey}
		toRem.secret, toRem.ciphertext = remKEM.Encapsulate()
		reply, err := exchangePlain(ctx, conn, &pb.PrefaceReply{MlKemCiphertext: toRem.ciphertext})
		if err != nil {
			return nil, err
		}
		toLoc := kemHalf{key: locKEMKey, ciphertext: reply.MlKemCiphertext}
		if toLoc.secret, err = locKEM.Decapsulate(toLoc.ciphertext); err != nil {
			return nil, fmt.Errorf("peer's ML-KEM ciphertext: %w", err)
		}
		return newSecretConnection(conn, loc, ephPublic(prefaceMsg.StsPublicKey), toLoc, toRem)
	}()
	if err != nil {
		return nil, err
	}
	return sc, nil
}

// exchangePlain sends msg in the clear and returns the message of the same type that the peer sends.
func exchangePlain[M protoutils.Message](ctx context.Context, conn Conn, msg M) (M, error) {
	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (M, error) {
		s.Spawn(func() error {
			if err := WriteSizedMsg(ctx, conn, protoutils.Marshal(msg)); err != nil {
				return err
			}
			return conn.Flush(ctx)
		})
		raw, err := ReadSizedMsg(ctx, conn, maxPrefaceSize)
		if err != nil {
			return utils.Zero[M](), fmt.Errorf("ReadSizedMsg(): %w", err)
		}
		got, err := protoutils.Unmarshal[M](raw)
		if err != nil {
			return utils.Zero[M](), fmt.Errorf("Unmarshal(): %w", err)
		}
		return got, nil
	})
}

// Writes encrypted frames of `totalFrameSize + aeadSizeOverhead`.
func (sc *SecretConnection) Write(ctx context.Context, data []byte) error {
	return sc.sendState.Lock(ctx, func(sendState *sendState) error {
		n := 0
		for {
			chunk := min(len(data), cap(sendState.data)-len(sendState.data))
			sendState.data = append(sendState.data, data[:chunk]...)
			n += chunk
			data = data[chunk:]
			if len(data) == 0 {
				return nil
			}
			if err := sc.flush(ctx, sendState); err != nil {
				return err
			}
		}
	})
}

func (sc *SecretConnection) flush(ctx context.Context, sendState *sendState) error {
	if len(sendState.data) == 0 {
		return nil
	}
	binary.LittleEndian.PutUint32(sendState.frame, uint32(len(sendState.data))) //nolint:gosec // data length bounded by frame size
	if sendState.nonce == math.MaxUint64 {
		return fmt.Errorf("nonce overflow")
	}
	var nonce [aeadNonceSize]byte
	binary.LittleEndian.PutUint64(nonce[4:], sendState.nonce)
	sendState.nonce += 1
	// We use a predeclared stack-allocated buffer, to prevent Seal from doing heap allocation.
	// I'm not sure whether this optimization is needed though.
	var sealedFrame [frameSize + aeadOverhead]byte
	err := sc.conn.Write(ctx, sendState.cipher.Seal(sealedFrame[:0], nonce[:], sendState.frame[:], nil))
	// Zeroize the frame to avoid resending data from the previous frame.
	// Security-wise it doesn't make any difference, it is here just to avoid people raising concerns.
	clear(sendState.frame)
	sendState.data = sendState.frame[dataSizeLen:dataSizeLen]
	return err
}

func (sc *SecretConnection) Read(ctx context.Context, data []byte) error {
	return sc.recvState.Lock(ctx, func(recvState *recvState) error {
		for len(data) > 0 {
			if len(recvState.data) == 0 {
				var sealedFrame [frameSize + aeadOverhead]byte
				if err := sc.conn.Read(ctx, sealedFrame[:]); err != nil {
					return err
				}
				if recvState.nonce == math.MaxUint64 {
					return fmt.Errorf("nonce overflow")
				}
				var nonce [aeadNonceSize]byte
				binary.LittleEndian.PutUint64(nonce[4:], recvState.nonce)
				recvState.nonce += 1
				if _, err := recvState.cipher.Open(recvState.frame[:0], nonce[:], sealedFrame[:], nil); err != nil {
					return fmt.Errorf("%w: %v", errAEAD, err)
				}
				dataSize := binary.LittleEndian.Uint32(recvState.frame)
				if dataSize > dataSizeMax {
					return errors.New("dataSize is greater than dataSizeMax")
				}
				recvState.data = recvState.frame[dataSizeLen : dataSizeLen+dataSize]
			}
			n := copy(data, recvState.data)
			data = data[n:]
			recvState.data = recvState.data[n:]
		}
		return nil
	})
}

// Implements Conn
func (sc *SecretConnection) Flush(ctx context.Context) error {
	return sc.sendState.Lock(ctx, func(sendState *sendState) error {
		return sc.flush(ctx, sendState)
	})
}

func (sc *SecretConnection) LocalAddr() netip.AddrPort  { return sc.conn.LocalAddr() }
func (sc *SecretConnection) RemoteAddr() netip.AddrPort { return sc.conn.RemoteAddr() }
func (sc *SecretConnection) Close()                     { sc.conn.Close() }

type ephPublic [32]byte

type ephSecret struct {
	secret [32]byte
	public ephPublic
}

func genEphKey() ephSecret {
	// TODO: Probably not a problem but ask Tony: different from the rust implementation (uses x25519-dalek),
	// we do not "clamp" the private key scalar:
	// see: https://github.com/dalek-cryptography/x25519-dalek/blob/34676d336049df2bba763cc076a75e47ae1f170f/src/x25519.rs#L56-L74
	public, secret, err := box.GenerateKey(crand.Reader)
	if err != nil {
		panic(fmt.Errorf("could not generate ephemeral key-pair: %w", err))
	}
	return ephSecret{
		secret: *secret,
		public: *public,
	}
}

type dhSecret [32]byte
type aeadSecret [chacha20poly1305.KeySize]byte

type aeadSecrets struct {
	send aeadSecret
	recv aeadSecret
}

func (s aeadSecret) Cipher() cipher.AEAD {
	// Never returns an error on input of correct size.
	return utils.OrPanic1(chacha20poly1305.New(s[:]))
}

func deriveAeadSecrets(secret []byte, locIsLeast bool) aeadSecrets {
	hkdf := hkdf.New(sha256.New, secret, nil, secretConnKeyAndChallengeGen)
	aead := aeadSecrets{}
	// hkdf reader never returns an error.
	utils.OrPanic1(io.ReadFull(hkdf, aead.send[:]))
	utils.OrPanic1(io.ReadFull(hkdf, aead.recv[:]))
	if locIsLeast {
		aead.send, aead.recv = aead.recv, aead.send
	}
	return aead
}

// computeDHSecret computes a Diffie-Hellman shared secret key
// from our own local private key and the other's public key.
func (s ephSecret) DhSecret(remPubKey ephPublic) (dhSecret, error) {
	dhSecretRaw, err := curve25519.X25519(s.secret[:], remPubKey[:])
	if err != nil {
		return dhSecret{}, fmt.Errorf("%w: %v", errDH, err)
	}
	return dhSecret(dhSecretRaw), nil
}
