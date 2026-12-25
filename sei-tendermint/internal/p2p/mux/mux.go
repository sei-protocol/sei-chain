// mux package provides a TCP connection multiplexer - it allows to run
// multiple reliable independent bidirectional streams over a single TCP connection:
// The data is sent in frames of bounded size in round robin fashion over all the streams
// (fairness). There is no head-of-line blocking: a sender is not allowed to send bytes,
// until peer allows it - a TCP-like buffer window is maintained: peer declares the
// maximal size of message it is willing to consume, and the number of messages it currently
// can buffer locally.
//
// Each mux stream has its own Kind number. Kind numbers are supposed to identify the stream-level communication
// protocol (for example, if you implement an RPC server on top of this multiplexer, each RPC will have its own Kind number).
//
// # LOW LEVEL PROTOCOL
//
// Multiplexer traffic consists of frames. Frame looks as follows:
// [header size (1B)] [header] [payload]
// Header is a binary protobuf message with size up to 255B (because size is sent as a single byte).
// This message is intentionally flat with a small number of fields (see mux.proto), so that it is encoded efficiently.
// In particular header contains PayloadSize field which indicates the size of the payload of the frame which is sent after the header.
// There are multiple frame types:
// * OPEN (opens a stream)
// * RESIZE (extends the window of the stream, allowing peer to send more messages)
// * MSG (actual payload of the stream)
// * CLOSE (closes the stream - this is the last frame of the stream)
package mux

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"google.golang.org/protobuf/proto"
)

const handshakeMaxSize = 10 * 1024 // 10kB

var errUnknownStream = errors.New("frame for an unknown stream")
var errTooManyAccepts = errors.New("too many concurrent accepted streams")
var errFrameAfterClose = errors.New("received frame after CLOSE frame")
var errTooManyMsgs = errors.New("too many messages")
var errTooLargeMsg = errors.New("message too large")
var errUnknownKind = errors.New("unknown kind")
var errStreamKindMismatch = errors.New("stream kind mismatch")
var errAlreadyOpened = errors.New("stream already opened")
var errAlreadyClosed = errors.New("stream already closed")

type Config struct {
	// Maximal number of bytes in a frame (excluding header).
	FrameSize uint64
	// Limits on the number of concurrent streams of each kind.
	Kinds map[StreamKind]*StreamKindConfig
}

type StreamKindConfig struct {
	// Name of the stream kind. Used for metrics.
	Name string
	// Maximal number of concurrent outbound streams.
	MaxConnects uint64
	// Maximal number of concurrent inbound streams.
	MaxAccepts uint64
}

type handshake struct {
	Kinds map[StreamKind]*StreamKindConfig
}

var handshakeConv = protoutils.Conv[*handshake, *pb.Handshake]{
	Encode: func(h *handshake) *pb.Handshake {
		kinds := make([]*pb.StreamKindConfig, 0, len(h.Kinds))
		for kind, c := range h.Kinds {
			kinds = append(kinds, &pb.StreamKindConfig{
				Kind:        uint64(kind),
				MaxConnects: c.MaxConnects,
				MaxAccepts:  c.MaxAccepts,
			})
		}
		return &pb.Handshake{Kinds: kinds}
	},
	Decode: func(x *pb.Handshake) (*handshake, error) {
		kinds := map[StreamKind]*StreamKindConfig{}
		for _, pc := range x.Kinds {
			kinds[StreamKind(pc.Kind)] = &StreamKindConfig{
				MaxConnects: pc.MaxConnects,
				MaxAccepts:  pc.MaxAccepts,
			}
		}
		return &handshake{Kinds: kinds}, nil
	},
}

type frame struct {
	Header  *pb.Header
	Payload []byte
}

type kindState struct {
	connectsQueue chan *streamState
	acceptsQueue  chan *streamState

	connectMetrics *metrics.Metrics
	acceptMetrics  *metrics.Metrics
}

type runnerInner struct {
	nextID     streamID
	streams    map[streamID]*streamState
	acceptsSem map[StreamKind]uint64
}

// State of the running multiplexer.
type runner struct {
	mux   *Mux
	inner utils.RWMutex[*runnerInner]
}

func newRunner(mux *Mux) *runner {
	return &runner{
		mux: mux,
		inner: utils.NewRWMutex(&runnerInner{
			nextID:     0,
			streams:    map[streamID]*streamState{},
			acceptsSem: map[StreamKind]uint64{},
		}),
	}
}

// getOrAccept() gets the current state of the stream for the given header message.
// If the stream does not exist yet, it tries to create it as an accept (inbound) stream.
// In that case the inbound stream limit for the given kind is checked.
func (r *runner) getOrAccept(h *pb.Header) (*streamState, error) {
	id := streamIDFromRemote(h.Id)
	kind := StreamKind(h.GetKind())
	for inner := range r.inner.RLock() {
		s, ok := inner.streams[id]
		if ok {
			if h.Kind != nil && s.kind != kind {
				return nil, errStreamKindMismatch
			}
			return s, nil
		}
	}
	if id.isConnect() || h.Kind == nil {
		return nil, errUnknownStream
	}
	for inner := range r.inner.Lock() {
		if inner.acceptsSem[kind] == 0 {
			return nil, errTooManyAccepts
		}
		inner.acceptsSem[kind] -= 1
		s := newStreamState(id, kind, r.mux.kinds[kind].acceptMetrics)
		inner.streams[id] = s
		return s, nil
	}
	panic("unreachable")
}

func (r *runner) newConnectStream(kind StreamKind, inner *runnerInner) *streamState {
	// Non-blocking since we just closed a connect Stream.
	s := newStreamState(inner.nextID, kind, r.mux.kinds[kind].connectMetrics)
	inner.streams[s.id] = s
	inner.nextID += 2
	return s
}

func (r *runner) tryPrune(id streamID) {
	for inner := range r.inner.Lock() {
		// Check if the stream is fully closed.
		s, ok := inner.streams[id]
		if !ok {
			return
		}
		for sInner := range s.inner.Lock() {
			// Waiting for localSent keeps a stream reusing the freed slot
			// from reaching the peer before this stream's CLOSE frame.
			if !sInner.closed.remote || !sInner.closed.localSent {
				return
			}
		}
		// Delete stream state.
		delete(inner.streams, id)
		// Free the stream capacity.
		if id.isConnect() {
			r.mux.kinds[s.kind].connectsQueue <- r.newConnectStream(s.kind, inner)
		} else {
			inner.acceptsSem[s.kind] += 1
		}
	}
}

// runSend handles the frame queue.
// The frames from all streams are interleaved in a round robin fashion.
// frames have bounded size to make sure that large messages do not slow down smaller ones.
// Stream priorities are not implemented (not needed).
// WARNING: it respects ctx only partially, because conn does not.
func (r *runner) runSend(ctx context.Context, conn conn.Conn) error {
	for {
		// Collect frames in round robin over streams.
		var frames []*frame
		flush := false
		for queue, ctrl := range r.mux.queue.Lock() {
			if err := ctrl.WaitUntil(ctx, func() bool { return len(queue) > 0 }); err != nil {
				return err
			}
			frames = make([]*frame, 0, len(queue))
			for id := range queue {
				frames = append(frames, queue.Pop(id, r.mux.cfg.FrameSize))
			}
			flush = len(queue) == 0
		}
		// Send the frames
		for _, f := range frames {
			id := streamID(f.Header.Id)
			if f.Header.GetMsgEnd() {
				// Notify sender about local buffer capacity.
				for inner := range r.inner.RLock() {
					if s, ok := inner.streams[id]; ok {
						for sInner, ctrl := range s.inner.Lock() {
							sInner.send.bufBegin += 1
							ctrl.Updated()
						}
					}
				}
			}
			// TODO(gprusak): this is counterintuitive asymmetric behavior:
			// * tryPrune in runRecv follows immediately remote close
			// * tryPrune in runSend happens with a delay (local close happens in Stream.close() call).
			// As a result runRecv might still be sending frames on behalf of a pruned stream.
			// Ownership of r.inner.streams should be clearer.
			if f.Header.GetClose() {
				for inner := range r.inner.RLock() {
					if s, ok := inner.streams[id]; ok {
						for sInner := range s.inner.Lock() {
							sInner.closed.localSent = true
						}
					}
				}
				r.tryPrune(id)
			}
			headerRaw, err := proto.Marshal(f.Header)
			if err != nil {
				panic(err)
			}
			if len(headerRaw) > math.MaxUint8 {
				return fmt.Errorf("frame header exceeds maximum size: %d", len(headerRaw))
			}
			headerLength := byte(len(headerRaw)) //nolint:gosec // headerRaw was checked against math.MaxUint8 immediately above.
			if err := conn.Write(ctx, []byte{headerLength}); err != nil {
				return err
			}
			if err := conn.Write(ctx, headerRaw); err != nil {
				return err
			}
			if err := conn.Write(ctx, f.Payload); err != nil {
				return err
			}
		}
		if flush {
			if err := conn.Flush(ctx); err != nil {
				return err
			}
		}
	}
}

// runRecv receives and processes the incoming frames sequentially.
func (r *runner) runRecv(ctx context.Context, conn conn.Conn) error {
	var payload []byte // reused: RemotePayload copies it
	for {
		// frame size is hard capped here at 255B.
		// Currently we have 7 varint fields (up to 77B)
		var headerSize [1]byte
		if err := conn.Read(ctx, headerSize[:]); err != nil {
			return err
		}
		headerRaw := make([]byte, headerSize[0])
		if err := conn.Read(ctx, headerRaw[:]); err != nil {
			return err
		}
		var h pb.Header
		if err := proto.Unmarshal(headerRaw, &h); err != nil {
			return err
		}
		s, err := r.getOrAccept(&h)
		if err != nil {
			return err
		}
		for sInner := range s.inner.Lock() {
			if sInner.closed.remote {
				return errFrameAfterClose
			}
		}
		// Process the frame content in order: OPEN, RESIZE, MSG, CLOSE
		if h.Kind != nil {
			if err := s.RemoteOpen(h.GetMaxMsgSize()); err != nil {
				return err
			}
			if !s.id.isConnect() {
				r.mux.kinds[s.kind].acceptsQueue <- s
			}
		}
		if we := h.GetWindowEnd(); we > 0 {
			s.RemoteWindowEnd(we)
		}
		if ps := h.GetPayloadSize(); ps > 0 {
			if err := s.RemotePayloadSize(ps); err != nil {
				return err
			}
			// Read the payload.
			payload = slices.Grow(payload[:0], int(ps))[:ps] //nolint:gosec // ps is bounded by RemotePayloadSize
			if err := conn.Read(ctx, payload); err != nil {
				return err
			}
			s.RemotePayload(payload)
		}
		if h.GetMsgEnd() {
			if err := s.RemoteMsgEnd(); err != nil {
				return err
			}
		}
		if h.GetClose() {
			if err := s.RemoteClose(); err != nil {
				return err
			}
			r.tryPrune(s.id)
		}
	}
}

// Run runs the multiplexer for the given connection.
// It closes the connection before return.
func (m *Mux) Run(ctx context.Context, conn conn.Conn) error {
	return utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		// Handshake exchange.
		handshake, err := scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (*handshake, error) {
			s.Spawn(func() error {
				handshakeRaw := handshakeConv.Marshal(&handshake{Kinds: m.cfg.Kinds})
				sizeRaw := binary.LittleEndian.AppendUint32(nil, uint32(len(handshakeRaw))) //nolint:gosec // handshake size bounded by handshakeMaxSize
				if err := conn.Write(ctx, sizeRaw); err != nil {
					return err
				}
				if err := conn.Write(ctx, handshakeRaw); err != nil {
					return err
				}
				return conn.Flush(ctx)
			})
			var sizeRaw [4]byte
			if err := conn.Read(ctx, sizeRaw[:]); err != nil {
				return nil, err
			}
			size := binary.LittleEndian.Uint32(sizeRaw[:])
			if size > handshakeMaxSize {
				return nil, fmt.Errorf("handshake too large")
			}
			handshakeRaw := make([]byte, size)
			if err := conn.Read(ctx, handshakeRaw); err != nil {
				return nil, err
			}
			return handshakeConv.Unmarshal(handshakeRaw)
		})
		if err != nil {
			return err
		}

		// Initialize runner with handshake data.
		r := newRunner(m)
		for inner := range r.inner.Lock() {
			for kind, cfg := range m.cfg.Kinds {
				remCfg, ok := handshake.Kinds[kind]
				if !ok {
					remCfg = &StreamKindConfig{}
				}
				inner.acceptsSem[kind] = min(cfg.MaxAccepts, remCfg.MaxConnects)
				for range min(cfg.MaxConnects, remCfg.MaxAccepts) {
					m.kinds[kind].connectsQueue <- r.newConnectStream(kind, inner)
				}
			}
		}
		// Run the tasks.
		s.Spawn(func() error { return r.runSend(ctx, conn) })
		s.Spawn(func() error { return r.runRecv(ctx, conn) })
		return nil
	}))
}

// queue is a queue of frames to send, consumed by runSend.
type queue map[streamID]*frame

// Get returns the frame corresponding to the given stream id.
// If it doesn't exist, it initializes the frame first.
func (q queue) Get(id streamID) *frame {
	f, ok := q[id]
	if ok {
		return f
	}
	q[id] = &frame{Header: &pb.Header{Id: uint64(id)}}
	return q[id]
}

// Pop removes a frame of the given stream from the queue.
// Panics if there is no frame for this id.
// If a frame is too large (payload larger than maxPayload) it splits
// the frame into 2 smaller ones and returns the first one.
func (q queue) Pop(id streamID, maxPayload uint64) *frame {
	f, ok := q[id]
	if !ok {
		panic(fmt.Errorf("missing frame"))
	}
	if uint64(len(f.Payload)) <= maxPayload {
		delete(q, id)
		return f
	}
	// Split the frame into first and second.
	first := &frame{
		Header: &pb.Header{
			Id:          f.Header.Id,
			Kind:        f.Header.Kind,
			MaxMsgSize:  f.Header.MaxMsgSize,
			WindowEnd:   f.Header.WindowEnd,
			PayloadSize: &maxPayload,
			// Close and MsgEnd fields are left in the second frame.
		},
		Payload: f.Payload[:maxPayload],
	}
	// Clear the fields from the first frame.
	f.Header.Kind = nil
	f.Header.MaxMsgSize = nil
	f.Header.WindowEnd = nil
	f.Payload = f.Payload[maxPayload:]
	f.Header.PayloadSize = new(uint64(len(f.Payload)))
	return first
}

type Mux struct {
	cfg   *Config
	kinds map[StreamKind]*kindState
	queue *utils.Watch[queue]
}

// NewMux constructs a new multipexer.
// Remember to spawn Mux.Run() afterwards.
func NewMux(cfg *Config) *Mux {
	kinds := map[StreamKind]*kindState{}
	for kind, c := range cfg.Kinds {
		kinds[kind] = &kindState{
			acceptsQueue:  make(chan *streamState, c.MaxAccepts),
			connectsQueue: make(chan *streamState, c.MaxConnects),

			acceptMetrics:  metrics.Get(metrics.RoleAccept, c.Name),
			connectMetrics: metrics.Get(metrics.RoleConnect, c.Name),
		}
	}
	queue := utils.NewWatch(queue{})
	return &Mux{cfg: cfg, kinds: kinds, queue: &queue}
}

// Connect establishes a new stream of the given kind.
// Blocks until the number of concurrent connects falls below the allowed limit.
// Then it waits until peer accepts the connection.
// Remember to Close() the stream after use.
func (m *Mux) Connect(ctx context.Context, kind StreamKind, maxMsgSize uint64, window uint64) (*Stream, error) {
	ks, ok := m.kinds[kind]
	if !ok {
		return nil, fmt.Errorf("%w %v", errUnknownKind, kind)
	}
	state, err := utils.Recv(ctx, ks.connectsQueue)
	if err != nil {
		return nil, err
	}
	s := &Stream{state, m.queue}
	if err := s.open(ctx, maxMsgSize, window); err != nil {
		return nil, err
	}
	return s, nil
}

// Accept accepts an incoming stream of the given kind.
// Blocks until peer opens a connect stream.
// Remember to Close() the stream after use.
func (m *Mux) Accept(ctx context.Context, kind StreamKind, maxMsgSize uint64, window uint64) (*Stream, error) {
	ks, ok := m.kinds[kind]
	if !ok {
		return nil, fmt.Errorf("%w %v", errUnknownKind, kind)
	}
	state, err := utils.Recv(ctx, ks.acceptsQueue)
	if err != nil {
		return nil, err
	}
	s := &Stream{state, m.queue}
	if err := s.open(ctx, maxMsgSize, window); err != nil {
		return nil, err
	}
	return s, nil
}
