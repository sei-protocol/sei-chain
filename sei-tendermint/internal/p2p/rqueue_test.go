package p2p

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

func TestQueuePruning(t *testing.T) {
	ctx := t.Context()
	rng := utils.TestRng()
	n := 20
	var want []int
	sq := NewQueue[int](n)
	for range 100 {
		// Send a bunch of messages.
		for range 30 {
			v := rng.Int()
			sq.Send(v, 10, int(v))
			want = append(want, int(v))
		}

		// Low priority messages should be dropped.
		slices.Sort(want)
		l := len(want)
		want = want[l-n:]
		if len(want) != sq.Len() {
			t.Fatalf("expected len %d, got %d", len(want), sq.Len())
		}

		// Receive a bunch of messages.
		for range 5 {
			got, err := sq.Recv(ctx)
			if err != nil {
				t.Fatal(err)
			}
			l := len(want)
			if want := want[l-1]; got != want {
				t.Fatalf("sq.Recv() = %d, want %d", got, want)
			}
			want = want[:l-1]
		}
		if len(want) != sq.Len() {
			t.Fatalf("expected len %d, got %d", len(want), sq.Len())
		}
	}
}

// Test that receivers are notified when a message is available.
func TestQueueConcurrency(t *testing.T) {
	ctx := t.Context()
	q1, q2 := NewQueue[RecvMsg[*TestMessage]](1), NewQueue[RecvMsg[*TestMessage]](1)

	if err := utils.IgnoreCancel(scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error {
			// Echo task.
			for {
				msg, err := q1.Recv(ctx)
				if err != nil {
					return err
				}
				q2.Send(msg, 12, 0)
			}
		})
		// Send and receive a bunch of messages.
		for range 100 {
			q1.Send(RecvMsg[*TestMessage]{From: "merlin", Message: &TestMessage{}}, 12, 0)
			if _, err := q2.Recv(ctx); err != nil {
				return err
			}
		}
		return nil
	})); err != nil {
		t.Fatal(err)
	}
}

func TestQueueByteLimit(t *testing.T) {
	ctx := t.Context()
	q := NewByteQueue[int](100, 50)

	// Equal priority: the oldest messages are pruned to stay within 50 bytes.
	for v := range 5 {
		q.Send(v, 10, 0)
		time.Sleep(15 * time.Millisecond)
	}
	if pruned := q.Send(5, 20, 0); !slices.Equal(pruned, []int{0, 1}) {
		t.Fatalf("Send() pruned %v, want [0 1]", pruned)
	}
	if got, want := q.Len(), 4; got != want {
		t.Fatalf("Len() = %d, want %d", got, want)
	}
	for _, want := range []int{5, 4, 3, 2} {
		got, err := q.Recv(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("Recv() = %d, want %d", got, want)
		}
	}

	// A single message larger than the limit is still delivered.
	if pruned := q.Send(6, 80, 0); len(pruned) != 0 {
		t.Fatalf("Send() pruned %v, want none", pruned)
	}
	time.Sleep(15 * time.Millisecond)
	if pruned := q.Send(7, 1, 0); !slices.Equal(pruned, []int{6}) {
		t.Fatalf("Send() pruned %v, want [6]", pruned)
	}
}

func TestQueueByteLimitTracksRecv(t *testing.T) {
	ctx := t.Context()
	q := NewByteQueue[int](100, 30)
	for round := range 10 {
		for v := range 3 {
			if pruned := q.Send(round*3+v, 10, 0); len(pruned) != 0 {
				t.Fatalf("round %d: Send() pruned %v, want none", round, pruned)
			}
		}
		for range 3 {
			if _, err := q.Recv(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestChannelRecvQueueBytes(t *testing.T) {
	budget := func(desc conn.ChannelDescriptor) int {
		for inner := range newChannel(desc).recvQueue.inner.Lock() {
			return inner.maxBytes
		}
		panic("unreachable")
	}
	desc := conn.ChannelDescriptor{RecvBufferCapacity: 4, RecvMessageCapacity: 100}
	require.Equal(t, 400, budget(desc), "RecvBufferCapacity messages of RecvMessageCapacity")

	desc.RecvQueueBytes = 1000
	require.Equal(t, 1000, budget(desc), "an explicit budget wins")
	require.Equal(t, 1000, budget(conn.ChannelDescriptor{RecvQueueBytes: 1000}.ToGeneric()), "ToGeneric keeps the budget")
}
