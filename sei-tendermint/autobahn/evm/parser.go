package evm

import (
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// minTxsPerHashWorker is the transaction count budgeted per hashing worker.
const minTxsPerHashWorker = 64

// Signer parses Ethereum transactions and optionally caches verified senders.
type Signer struct {
	signer  ethtypes.Signer
	workers int
	cache   utils.Option[*utils.Mutex[*cache[common.Hash, common.Address]]]
	// pqState opens the committed state PQ public keys are read from, and a function that releases it.
	pqState func() (PQState, func())
	pqKeys  *pqKeys
}

// SetPQState sets how the signer reads PQ keys ahead of execution. Call it before parsing. Without it, a
// block's PQ signatures are first checked when the block executes, and none can be submitted.
func (s *Signer) SetPQState(open func() (PQState, func())) { s.pqState, s.pqKeys = open, newPQKeys() }

// checkPQ checks the signatures txs carry against committed state. A nil entry of txs is skipped.
func (s *Signer) checkPQ(txs []*EvmTx, m *pqMetrics) {
	if s.pqState == nil {
		return
	}
	var proofs []*pqProof
	for _, tx := range txs {
		if tx != nil && tx.pq != nil && tx.pq.leaves != nil {
			proofs = append(proofs, tx.pq.proofs...)
		}
	}
	if len(proofs) == 0 {
		return
	}
	state, release := s.pqState()
	defer release()
	forEach(len(proofs), min(s.workers, len(proofs)), func(i int) { proofs[i].check(state, s.pqKeys.load, m) })
}

// NewSigner returns a transaction signer with the given cache capacity and worker count.
// A zero cache capacity disables caching; zero workers uses GOMAXPROCS.
func NewSigner(signer ethtypes.Signer, cacheCapacity, workers int) *Signer {
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	s := &Signer{signer: signer, workers: workers}
	if cacheCapacity > 0 {
		s.cache = utils.Some(new(utils.NewMutex(new(newCache[common.Hash, common.Address](cacheCapacity)))))
	}
	return s
}

// Remember caches the verified sender of tx when caching is enabled. A PQ transaction names its sender.
func (s *Signer) Remember(tx EvmTx) {
	if tx.pq != nil {
		return
	}
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			senders.push(tx.Hash(), tx.Sender())
		}
	}
}

// ForgetTxs removes the senders of txs from the cache when caching is enabled.
func (s *Signer) ForgetTxs(txs []EvmTx) {
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			for _, tx := range txs {
				senders.pop(tx.Hash())
			}
		}
	}
}

// ParseTx parses a replay-protected transaction and returns its verified sender. Its errors are
// marked with ErrTxRejected.
func (s *Signer) ParseTx(raw RawTx) (EvmTxRaw, error) {
	txs, err := s.ParseSubmission(raw)
	if err != nil {
		return EvmTxRaw{}, err
	}
	if len(txs) != 1 {
		return EvmTxRaw{}, fmt.Errorf("%w: a batch is not one transaction", ErrTxRejected)
	}
	return txs[0], nil
}

// ParseSubmission parses what a sender submits, a replay-protected transaction or a whole PQ batch, and
// returns its transactions in nonce order with their verified sender. Its errors are marked with
// ErrTxRejected.
func (s *Signer) ParseSubmission(raw RawTx) ([]EvmTxRaw, error) {
	txs, err := s.parseSubmission(append(RawTx(nil), raw...))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTxRejected, err)
	}
	return txs, nil
}

func (s *Signer) parseSubmission(raw RawTx) ([]EvmTxRaw, error) {
	parts := []RawTx{raw}
	if len(raw) > 0 && raw[0] == PQBatchType {
		var err error
		if parts, err = splitPQBatch(raw); err != nil {
			return nil, err
		}
	}
	decoded := make([]*EvmTx, len(parts))
	for i, part := range parts {
		tx, err := decodeWire(part)
		if err != nil {
			return nil, err
		}
		if err := s.Admits(tx.tx); err != nil {
			return nil, err
		}
		decoded[i] = &tx
	}
	if decoded[0].pq == nil {
		if len(parts) != 1 {
			return nil, errPQAlone
		}
		sender, err := s.sender(*decoded[0])
		if err != nil {
			return nil, err
		}
		decoded[0].sender = sender
		return []EvmTxRaw{{evmTx: *decoded[0], raw: parts[0]}}, nil
	}
	return s.verifySubmittedPQ(decoded, parts)
}

// verifySubmittedPQ checks that txs are one PQ transaction or one whole batch, in nonce order, and that their
// signature is valid.
func (s *Signer) verifySubmittedPQ(txs []*EvmTx, raw []RawTx) ([]EvmTxRaw, error) {
	lead := txs[0].pq
	if max(int(lead.span.count), 1) != len(txs) || lead.leaves == nil {
		return nil, errPQAlone
	}
	errs := make([]error, len(txs))
	linkPQBatches(txs, errs)
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	s.checkPQ(txs[:1], pqAdmission)
	switch proof := lead.proofs[0]; {
	case proof.checkedBy == (PQKeyID{}):
		return nil, errPQNoKey
	case !proof.valid:
		return nil, errPQSignature
	}
	out := make([]EvmTxRaw, len(txs))
	for i, tx := range txs {
		if tx.pq == nil || tx.pq.span != lead.span || tx.Nonce() != txs[0].Nonce()+uint64(i) { //nolint:gosec // i is non-negative.
			return nil, errPQAlone
		}
		out[i] = EvmTxRaw{evmTx: *tx, raw: raw[i]}
	}
	return out, nil
}

// sender returns the sender of a classical transaction, reusing one verified before.
func (s *Signer) sender(tx EvmTx) (common.Address, error) {
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			if sender, ok := senders.get(tx.Hash()).Get(); ok {
				return sender, nil
			}
		}
	}
	return ethtypes.Sender(s.signer, tx.tx)
}

// DroppedTx is a transaction that a check rejected.
type DroppedTx struct {
	// Index is the position of the transaction in the list that the check received.
	Index int
	// Err is the reason the transaction was rejected.
	Err error
}

// ParseTxs is the strict form of ParseValidTxs. It fails when any transaction is rejected, and
// reports the rejected transaction with the lowest index.
func (s *Signer) ParseTxs(raw []RawTx) ([]EvmTx, error) {
	txs, dropped := s.ParseValidTxs(raw)
	if len(dropped) > 0 {
		return nil, fmt.Errorf("parse tx %d: %w", dropped[0].Index, dropped[0].Err)
	}
	return txs, nil
}

// ParseValidTxs parses replay-protected transactions, reusing cached senders or recovering them.
// It returns the parsed transactions in input order, and one DroppedTx per rejected transaction in
// index order. Which transactions it rejects is part of consensus, so every node must run the same
// rules, and a change to them, including a go-ethereum decoding change, needs a coordinated upgrade.
//
// A PQ transaction comes back with the sender it claims, whether or not its signature is valid, because
// that depends on state: CheckAuthorized decides when the block executes.
func (s *Signer) ParseValidTxs(raw []RawTx) ([]EvmTx, []DroppedTx) {
	if len(raw) == 0 {
		return []EvmTx{}, nil
	}
	workers := s.workers
	signer := s.signer
	cached, useCache := s.cache.Get()
	start := time.Now()
	decoded := make([]*EvmTx, len(raw))
	resolved := make([]EvmTx, len(raw))
	// Each index has its own slot, so the result does not depend on the worker count.
	errs := make([]error, len(raw))
	var missing []bool
	if useCache {
		missing = make([]bool, len(raw))
	}
	hashWorkers := min(workers, (len(raw)+minTxsPerHashWorker-1)/minTxsPerHashWorker)
	forEach(len(raw), hashWorkers, func(i int) {
		tx, err := decodeWire(raw[i])
		if err != nil {
			errs[i] = err
			return
		}
		if err := s.Admits(tx.tx); err != nil {
			errs[i] = err
			return
		}
		tx.Hash()
		decoded[i] = &tx
	})
	linkPQBatches(decoded, errs)
	parsePhase.WithLabelValues("decode").Observe(time.Since(start).Seconds())
	missingCount := 0
	for i, tx := range decoded {
		if tx != nil && tx.pq != nil {
			resolved[i] = *tx
		} else if tx != nil {
			missingCount++
		}
	}
	if useCache {
		// Hashing, validation, allocation, and recovery stay outside the cache lock.
		for senders := range cached.Lock() {
			for i, tx := range decoded {
				if tx == nil || tx.pq != nil {
					continue
				}
				if sender, ok := senders.get(tx.Hash()).Get(); ok {
					resolved[i] = EvmTx{tx: tx.tx, sender: sender}
					missingCount--
				} else {
					missing[i] = true
				}
			}
		}
	}
	parsedTxs.WithLabelValues("verified").Add(float64(len(raw) - missingCount))
	parsedTxs.WithLabelValues("unverified").Add(float64(missingCount))
	start = time.Now()
	defer func() { parsePhase.WithLabelValues("verify").Observe(time.Since(start).Seconds()) }()
	s.checkPQ(decoded, pqBlock)
	if missingCount == 0 {
		return keepParsed(resolved, errs)
	}
	// Signature recovery remains parallel even for small batches of cache misses.
	forEach(len(raw), min(workers, missingCount), func(i int) {
		if decoded[i] == nil || decoded[i].pq != nil || (useCache && !missing[i]) {
			return
		}
		sender, err := ethtypes.Sender(signer, decoded[i].tx)
		if err != nil {
			errs[i] = err
			return
		}
		resolved[i] = EvmTx{tx: decoded[i].tx, sender: sender}
	})
	return keepParsed(resolved, errs)
}

// keepParsed returns the entries of resolved whose error is nil, and a DroppedTx for each other one.
func keepParsed(resolved []EvmTx, errs []error) ([]EvmTx, []DroppedTx) {
	var dropped []DroppedTx
	for i, err := range errs {
		if err != nil {
			dropped = append(dropped, DroppedTx{Index: i, Err: err})
		}
	}
	if len(dropped) == 0 {
		return resolved, nil
	}
	txs := make([]EvmTx, 0, len(resolved)-len(dropped))
	for i, tx := range resolved {
		if errs[i] == nil {
			txs = append(txs, tx)
		}
	}
	return txs, dropped
}

// Admits checks replay protection, chain ID, transaction-type support, and that the fees and cost
// fit in 256 bits. Its result is part of consensus, so a change to these checks needs a coordinated
// upgrade.
func (s *Signer) Admits(tx *ethtypes.Transaction) error {
	if !tx.Protected() {
		return errors.New("unprotected Ethereum transaction")
	}
	if tx.Type() == ethtypes.BlobTxType {
		return fmt.Errorf("unsupported transaction type: %w", ethtypes.ErrTxTypeNotSupported)
	}
	chainID := s.signer.ChainID()
	if chainID == nil || tx.ChainId().Cmp(chainID) != 0 {
		return fmt.Errorf("%w: expected %v, got %s", ethtypes.ErrInvalidChainId, chainID, tx.ChainId())
	}
	// GasFeeCap is the gas price for legacy and access-list transactions.
	if feeCap := tx.GasFeeCap(); feeCap.BitLen() > 256 {
		return fmt.Errorf("%w: bit length: %d", core.ErrFeeCapVeryHigh, feeCap.BitLen())
	}
	if tipCap := tx.GasTipCap(); tipCap.BitLen() > 256 {
		return fmt.Errorf("%w: bit length: %d", core.ErrTipVeryHigh, tipCap.BitLen())
	}
	// No balance covers a cost beyond 256 bits, so execution would refuse the transaction anyway.
	if cost := tx.Cost(); cost.BitLen() > 256 {
		return fmt.Errorf("%w: required balance exceeds 256 bits", core.ErrInsufficientFunds)
	}
	// SignatureValues checks transaction-type support before inspecting the signature.
	// A zero signature probes support without recovering the sender.
	var probe [crypto.SignatureLength]byte
	_, _, _, err := s.signer.SignatureValues(tx, probe[:])
	return err
}
