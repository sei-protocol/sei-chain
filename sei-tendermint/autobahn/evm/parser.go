package evm

import (
	"errors"
	"fmt"
	"math/big"
	"runtime"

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

// NewChainSigner returns a transaction signer for chainID under the latest fork rules, with the given
// cache capacity and worker count.
func NewChainSigner(chainID uint64, cacheCapacity, workers int) *Signer {
	return NewSigner(ethtypes.LatestSignerForChainID(new(big.Int).SetUint64(chainID)), cacheCapacity, workers)
}

// Remember caches the verified sender of tx when caching is enabled.
func (s *Signer) Remember(tx EvmTx) {
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			senders.push(tx.Hash(), tx.Sender())
		}
	}
}

// RememberTxs caches the verified senders of txs in one hold of the cache lock when caching is enabled.
func (s *Signer) RememberTxs(txs []EvmTx) {
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			for _, tx := range txs {
				senders.push(tx.Hash(), tx.Sender())
			}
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
	raw = append(RawTx(nil), raw...)
	tx := new(ethtypes.Transaction)
	if err := tx.UnmarshalBinary(raw); err != nil {
		return EvmTxRaw{}, fmt.Errorf("%w: %w", ErrTxRejected, err)
	}
	if err := s.Admits(tx); err != nil {
		return EvmTxRaw{}, fmt.Errorf("%w: %w", ErrTxRejected, err)
	}
	hash := tx.Hash()
	if cached, ok := s.cache.Get(); ok {
		for senders := range cached.Lock() {
			if sender, ok := senders.get(hash).Get(); ok {
				return EvmTxRaw{tx: tx, sender: sender, raw: raw}, nil
			}
		}
	}
	sender, err := ethtypes.Sender(s.signer, tx)
	if err != nil {
		return EvmTxRaw{}, fmt.Errorf("%w: %w", ErrTxRejected, err)
	}
	return EvmTxRaw{tx: tx, sender: sender, raw: raw}, nil
}

// DroppedTx is a transaction that a check rejected.
type DroppedTx struct {
	// Index is the position of the transaction in the list that the check received.
	Index int
	// Err is the reason the transaction was rejected.
	Err error
}

// ParseTxs is the strict form of ParseValidTxs. It fails when any transaction is rejected, with an
// error marked with ErrTxRejected. It reports the lowest index that decoding or Admits rejects, and
// then recovers no sender. Otherwise it reports the lowest index whose sender recovery fails.
func (s *Signer) ParseTxs(raw []RawTx) ([]EvmTx, error) {
	if len(raw) == 0 {
		return []EvmTx{}, nil
	}
	decoded, errs := s.decodeTxs(raw)
	// One rejection rejects the whole list, so the parse skips the costly sender recovery.
	if err := firstRejection(errs); err != nil {
		return nil, err
	}
	txs := s.resolveSenders(decoded, errs)
	if err := firstRejection(errs); err != nil {
		return nil, err
	}
	return txs, nil
}

// ParseValidTxs parses replay-protected transactions, reusing cached senders or recovering them.
// It returns the parsed transactions in input order, and one DroppedTx per rejected transaction in
// index order. Which transactions it rejects is part of consensus, so every node must run the same
// rules, and a change to them, including a go-ethereum decoding change, needs a coordinated upgrade.
func (s *Signer) ParseValidTxs(raw []RawTx) ([]EvmTx, []DroppedTx) {
	if len(raw) == 0 {
		return []EvmTx{}, nil
	}
	decoded, errs := s.decodeTxs(raw)
	return keepParsed(s.resolveSenders(decoded, errs), errs)
}

// decodeTxs decodes each raw transaction and checks it with Admits. It returns the decoded
// transaction of each index, nil where the transaction is rejected, and the rejection of each index.
func (s *Signer) decodeTxs(raw []RawTx) ([]*ethtypes.Transaction, []error) {
	decoded := make([]*ethtypes.Transaction, len(raw))
	// Each index has its own slot, so the result does not depend on the worker count.
	errs := make([]error, len(raw))
	hashWorkers := min(s.workers, (len(raw)+minTxsPerHashWorker-1)/minTxsPerHashWorker)
	forEach(len(raw), hashWorkers, func(i int) {
		tx := new(ethtypes.Transaction)
		if err := tx.UnmarshalBinary(raw[i]); err != nil {
			errs[i] = err
			return
		}
		if err := s.Admits(tx); err != nil {
			errs[i] = err
			return
		}
		tx.Hash()
		decoded[i] = tx
	})
	return decoded, errs
}

// resolveSenders finds the sender of each decoded transaction, from the cache or by recovery, and
// records each recovery failure in errs. It returns the parsed transaction of each index.
func (s *Signer) resolveSenders(decoded []*ethtypes.Transaction, errs []error) []EvmTx {
	workers := s.workers
	signer := s.signer
	cached, useCache := s.cache.Get()
	resolved := make([]EvmTx, len(decoded))
	var missing []bool
	if useCache {
		missing = make([]bool, len(decoded))
	}
	missingCount := 0
	for _, tx := range decoded {
		if tx != nil {
			missingCount++
		}
	}
	if useCache {
		// Hashing, validation, allocation, and recovery stay outside the cache lock.
		for senders := range cached.Lock() {
			for i, tx := range decoded {
				if tx == nil {
					continue
				}
				if sender, ok := senders.get(tx.Hash()).Get(); ok {
					resolved[i] = EvmTx{tx: tx, sender: sender}
					missingCount--
				} else {
					missing[i] = true
				}
			}
		}
	}
	if missingCount == 0 {
		return resolved
	}
	// Signature recovery remains parallel even for small batches of cache misses.
	forEach(len(decoded), min(workers, missingCount), func(i int) {
		if decoded[i] == nil || (useCache && !missing[i]) {
			return
		}
		sender, err := ethtypes.Sender(signer, decoded[i])
		if err != nil {
			errs[i] = err
			return
		}
		resolved[i] = EvmTx{tx: decoded[i], sender: sender}
	})
	return resolved
}

// firstRejection returns the error of the lowest rejected index, marked with ErrTxRejected, or nil
// when no index is rejected.
func firstRejection(errs []error) error {
	for i, err := range errs {
		if err != nil {
			return fmt.Errorf("%w: parse tx %d: %w", ErrTxRejected, i, err)
		}
	}
	return nil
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
