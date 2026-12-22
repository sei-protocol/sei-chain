package receipthash

import (
	"bytes"
	"math/big"
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// randomHashableReceipts returns count random receipts. About a quarter of them create a contract and have no
// recipient.
func randomHashableReceipts(rng *rand.Rand, count int) []HashableReceipt {
	receipts := make([]HashableReceipt, 0, count)
	for range count {
		receipt := HashableReceipt{
			succeeded:         rng.Intn(2) == 1,
			txHash:            randomHash(rng),
			gasUsed:           rng.Uint64() >> rng.Intn(64),
			logs:              randomHashableLogs(rng, rng.Intn(5)),
			txType:            uint8(rng.Intn(5)), //nolint:gosec // G115 - small test values
			from:              randomAddress(rng),
			effectiveGasPrice: randomEffectiveGasPrice(rng),
		}
		if rng.Intn(4) == 0 {
			receipt.contractAddress = utils.Some(randomAddress(rng))
		} else {
			receipt.to = utils.Some(randomAddress(rng))
		}
		receipts = append(receipts, receipt)
	}
	return receipts
}

// randomEffectiveGasPrice returns a random price of at most 96 bits, its width spread evenly over 0 to 96 bits.
func randomEffectiveGasPrice(rng *rand.Rand) *big.Int {
	var bytes [effectiveGasPriceLen]byte
	_, _ = rng.Read(bytes[:])
	price := new(big.Int).SetBytes(bytes[:])
	price.Rsh(price, uint(rng.Intn(maxEffectiveGasPriceBits+1))) //nolint:gosec // G115 - small test values
	// Copied as NewHashableReceipt() copies a price, so a receipt that went through it compares equal.
	return new(big.Int).Set(price)
}

// randomHashableLogs returns count random logs, each with 0 to 4 topics and 0 to 64 bytes of data.
func randomHashableLogs(rng *rand.Rand, count int) []HashableLog {
	logs := make([]HashableLog, 0, count)
	for range count {
		log := HashableLog{
			address: randomAddress(rng),
			topics:  make([]common.Hash, rng.Intn(maxLogTopics+1)),
			data:    make([]byte, rng.Intn(65)),
		}
		for i := range log.topics {
			log.topics[i] = randomHash(rng)
		}
		_, _ = rng.Read(log.data)
		logs = append(logs, log)
	}
	return logs
}

// randomHash returns a random hash.
func randomHash(rng *rand.Rand) common.Hash {
	var hash common.Hash
	_, _ = rng.Read(hash[:])
	return hash
}

// randomAddress returns a random address.
func randomAddress(rng *rand.Rand) common.Address {
	var address common.Address
	_, _ = rng.Read(address[:])
	return address
}

// repeatedHash returns a hash whose every byte is b.
func repeatedHash(b byte) common.Hash {
	return common.BytesToHash(bytes.Repeat([]byte{b}, common.HashLength))
}

// repeatedAddress returns an address whose every byte is b.
func repeatedAddress(b byte) common.Address {
	return common.BytesToAddress(bytes.Repeat([]byte{b}, common.AddressLength))
}

// specHashableLogs returns two fixed logs: one with a topic and data, and one with neither.
func specHashableLogs() (HashableLog, HashableLog) {
	log0 := HashableLog{
		address: repeatedAddress(0x11),
		topics:  []common.Hash{repeatedHash(0x22)},
		data:    []byte{0xbe, 0xef},
	}
	log1 := HashableLog{
		address: repeatedAddress(0x33),
		topics:  []common.Hash{},
		data:    []byte{},
	}
	return log0, log1
}

// specHashableReceipts returns three fixed receipts: a call with two logs, a reverted call, and a contract creation.
// Each call returns new receipts and logs, so a test may mutate them.
func specHashableReceipts() []HashableReceipt {
	log0, log1 := specHashableLogs()
	_, log1Copy := specHashableLogs()
	return []HashableReceipt{
		{
			succeeded:         true,
			txHash:            repeatedHash(0xaa),
			gasUsed:           21000,
			logs:              []HashableLog{log0, log1},
			txType:            2,
			from:              repeatedAddress(0x44),
			to:                utils.Some(repeatedAddress(0x55)),
			effectiveGasPrice: big.NewInt(1_000_000_000),
		},
		{
			succeeded:         false,
			txHash:            repeatedHash(0xbb),
			gasUsed:           250000,
			logs:              []HashableLog{},
			txType:            0,
			from:              repeatedAddress(0x66),
			to:                utils.Some(repeatedAddress(0x55)),
			effectiveGasPrice: big.NewInt(7),
		},
		{
			succeeded:         true,
			txHash:            repeatedHash(0xcc),
			gasUsed:           50000,
			logs:              []HashableLog{log1Copy},
			txType:            2,
			from:              repeatedAddress(0x44),
			contractAddress:   utils.Some(repeatedAddress(0x77)),
			effectiveGasPrice: big.NewInt(1_000_000_000),
		},
	}
}

// newSpecReceiptWithPrice returns the first receipt of specHashableReceipts() built by NewHashableReceipt() with price
// as its effective gas price.
func newSpecReceiptWithPrice(price *big.Int) (HashableReceipt, error) {
	spec := specHashableReceipts()[0]
	return NewHashableReceipt(spec.succeeded, spec.txHash, spec.gasUsed, spec.txType, spec.from, spec.to,
		spec.contractAddress, price, spec.logs)
}

func TestNewHashableReceiptAcceptsEveryPriceOf96Bits(t *testing.T) {
	maxPrice := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), maxEffectiveGasPriceBits), big.NewInt(1))
	for _, price := range []*big.Int{new(big.Int), big.NewInt(1), new(big.Int).Lsh(big.NewInt(1), 64), maxPrice} {
		receipt, err := newSpecReceiptWithPrice(price)
		require.NoError(t, err, "price %s", price)
		require.Equal(t, price, receipt.EffectiveGasPrice())
		decoded, err := DeserializeReceipt(SerializeReceipt(receipt))
		require.NoError(t, err, "price %s", price)
		require.Equal(t, 0, price.Cmp(decoded.EffectiveGasPrice()), "price %s", price)
	}
}

func TestNewHashableReceiptRejectsInvalidPrices(t *testing.T) {
	testCases := map[string]*big.Int{
		"nil":      nil,
		"negative": big.NewInt(-1),
		"97 bits":  new(big.Int).Lsh(big.NewInt(1), maxEffectiveGasPriceBits),
	}
	for name, price := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := newSpecReceiptWithPrice(price)
			require.Error(t, err)
		})
	}
}

// The receipt holds its own copy of the price: neither the caller's value nor the getter's result aliases it.
func TestHashableReceiptPriceIsNotAliased(t *testing.T) {
	price := big.NewInt(1_000_000_000)
	receipt, err := newSpecReceiptWithPrice(price)
	require.NoError(t, err)
	want := SerializeReceipt(receipt)

	price.SetInt64(1)
	receipt.EffectiveGasPrice().SetInt64(2)
	require.Equal(t, want, SerializeReceipt(receipt))
	require.Equal(t, big.NewInt(1_000_000_000), receipt.EffectiveGasPrice())
}

func TestNewHashableLogRejectsFiveTopics(t *testing.T) {
	_, err := NewHashableLog(repeatedAddress(0x11), make([]common.Hash, maxLogTopics+1), nil)
	require.Error(t, err)
	log, err := NewHashableLog(repeatedAddress(0x11), make([]common.Hash, maxLogTopics), []byte{1})
	require.NoError(t, err)
	require.Equal(t, repeatedAddress(0x11), log.Address())
	require.Len(t, log.Topics(), maxLogTopics)
	require.Equal(t, []byte{1}, log.Data())
}

func TestHashableReceiptGettersReturnItsFields(t *testing.T) {
	receipt := specHashableReceipts()[2]
	require.True(t, receipt.Succeeded())
	require.Equal(t, repeatedHash(0xcc), receipt.TxHash())
	require.Equal(t, uint64(50000), receipt.GasUsed())
	require.Equal(t, uint8(2), receipt.TxType())
	require.Equal(t, repeatedAddress(0x44), receipt.From())
	require.Equal(t, utils.None[common.Address](), receipt.To())
	require.Equal(t, utils.Some(repeatedAddress(0x77)), receipt.ContractAddress())
	require.Equal(t, big.NewInt(1_000_000_000), receipt.EffectiveGasPrice())
	require.Len(t, receipt.Logs(), 1)
}

// convertToEthReceipt returns hashable as a go-ethereum receipt, sharing its topics, data and price.
func convertToEthReceipt(hashable HashableReceipt) *ethtypes.Receipt {
	receipt := &ethtypes.Receipt{
		Type:              hashable.TxType(),
		TxHash:            hashable.TxHash(),
		GasUsed:           hashable.GasUsed(),
		EffectiveGasPrice: hashable.effectiveGasPrice,
		ContractAddress:   hashable.ContractAddress().Or(common.Address{}),
		Logs:              make([]*ethtypes.Log, len(hashable.Logs())),
	}
	if hashable.Succeeded() {
		receipt.Status = ethtypes.ReceiptStatusSuccessful
	}
	for i, log := range hashable.Logs() {
		receipt.Logs[i] = &ethtypes.Log{Address: log.Address(), Topics: log.Topics(), Data: log.Data()}
	}
	return receipt
}

func TestConvertEthReceiptToHashableReceiptKeepsEveryHashedField(t *testing.T) {
	for i, want := range specHashableReceipts() {
		got, err := ConvertEthReceiptToHashableReceipt(convertToEthReceipt(want), want.From(), want.To())
		require.NoError(t, err, "receipt %d", i)
		require.Equal(t, want, got, "receipt %d", i)
	}
}

func TestConvertEthReceiptToHashableReceiptRejectsMalformedReceipts(t *testing.T) {
	testCases := map[string]func(receipt *ethtypes.Receipt){
		"status above 1": func(receipt *ethtypes.Receipt) { receipt.Status = 2 },
		"nil log":        func(receipt *ethtypes.Receipt) { receipt.Logs[0] = nil },
		"five topics": func(receipt *ethtypes.Receipt) {
			receipt.Logs[0].Topics = make([]common.Hash, maxLogTopics+1)
		},
		"no price": func(receipt *ethtypes.Receipt) { receipt.EffectiveGasPrice = nil },
		"price wider than 96 bits": func(receipt *ethtypes.Receipt) {
			receipt.EffectiveGasPrice = new(big.Int).Lsh(big.NewInt(1), maxEffectiveGasPriceBits)
		},
	}
	for name, corrupt := range testCases {
		t.Run(name, func(t *testing.T) {
			spec := specHashableReceipts()[0]
			receipt := convertToEthReceipt(spec)
			corrupt(receipt)
			_, err := ConvertEthReceiptToHashableReceipt(receipt, spec.From(), spec.To())
			require.Error(t, err)
		})
	}
	t.Run("nil receipt", func(t *testing.T) {
		_, err := ConvertEthReceiptToHashableReceipt(nil, common.Address{}, utils.None[common.Address]())
		require.Error(t, err)
	})
}
