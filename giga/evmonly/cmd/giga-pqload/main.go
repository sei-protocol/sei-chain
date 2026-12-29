// Command giga-pqload drives native transfers at a Giga PQ network, signed with ML-DSA-44 alone or in batches,
// and measures how long they take to be readable from a full node. It is benchmark-only.
//
// Run it from --shards pods. "genesis" prints the accounts that exist at genesis, "setup" creates and funds each
// shard's accounts from them, "deploy" creates a contract, and "pq" sends the load. sei-load can send from the
// same accounts, with auth.keyAddresses and the same seed.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudflare/circl/sign"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	evmruntime "github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

var (
	mode       = flag.String("mode", "pq", "genesis, validator-key, setup, deploy or pq")
	endpoints  = flag.String("endpoints", "", "comma-separated EVM RPC URLs to send to; {i} expands to one per validator")
	readers    = flag.String("readers", "", "comma-separated full node EVM RPC URLs latency is measured at")
	validators = flag.Int("validators", 40, "")
	seed       = flag.String("seed", "giga-pq", "")
	schemeName = flag.String("scheme", "ML-DSA-44", "PQ scheme of the accounts and validators: ML-DSA-44, ML-DSA-65 or ML-DSA-87")
	shard      = flag.Int("shard", 0, "")
	shards     = flag.Int("shards", 40, "")
	senders    = flag.Int("senders", 8000, "sending accounts of each shard")
	receivers  = flag.Int("receivers", 12000, "receiving accounts of each shard, paid in turn")
	pqBatch    = flag.Int("pq-batch", 16, "transactions one PQ signature covers")
	perRequest = flag.Int("per-request", 4, "senders per JSON-RPC request")
	stepsFlag  = flag.String("steps", "1000:1m", "whole-run tps:duration, comma-separated")
	chainID    = flag.Int64("chain-id", 713950, "")
	contracts  = flag.String("contracts", "", "comma-separated files of hex creation code whose contracts genesis holds, at the addresses it logs")
	startAt    = flag.Int64("start-at", 0, "unix time every shard starts at")
	sampleRate = flag.Float64("samples", 2, "latency samples per second")

	client = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 256, MaxConnsPerHost: 256}}
	feeCap = big.NewInt(1_000_000_000_000)
	tip    = big.NewInt(1_000_000_000)
	stats  counters
)

type counters struct {
	sent, accepted, refused, skipped atomic.Int64
	lastErr                          atomic.Pointer[string]
}

func (c *counters) fail(n int, err string) {
	c.refused.Add(int64(n))
	c.lastErr.Store(&err)
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

type account struct {
	address common.Address
	pqKey   sign.PrivateKey
	nonce   uint64
	known   bool
}

func (a *account) public() []byte { return must(a.pqKey.Public().(sign.PublicKey).MarshalBinary()) }

func seedOf(kind string, shard, index int) [32]byte {
	var at [16]byte
	binary.BigEndian.PutUint64(at[:8], uint64(shard)) //nolint:gosec // non-negative
	binary.BigEndian.PutUint64(at[8:], uint64(index)) //nolint:gosec // non-negative
	return crypto.Keccak256Hash([]byte(kind), []byte(*seed), at[:])
}

func derive(kind string, shard, index int) *account {
	keySeed := seedOf(kind, shard, index)
	return accountOf(&keySeed)
}

// pqScheme is the scheme --scheme names.
func pqScheme() *pqsig.Scheme {
	s, ok := pqsig.ByName(*schemeName)
	if !ok {
		log.Fatalf("unknown PQ scheme %q", *schemeName)
	}
	return s
}

func accountOf(keySeed *[32]byte) *account {
	pk, sk := pqScheme().DeriveKey(keySeed[:])
	return &account{address: must(abevm.PQAddress(must(pk.MarshalBinary()))), pqKey: sk}
}

// deriveSender returns the account that sei-load derives for the same seed, shard and index.
func deriveSender(index int) *account {
	keySeed := seedOf("seiload/accounts/", *shard, index)
	return accountOf(&keySeed)
}

func deriveSenders() []*account {
	out := make([]*account, *senders)
	var wg sync.WaitGroup
	workers := runtime.GOMAXPROCS(0)
	for w := range workers {
		wg.Go(func() {
			for i := w; i < len(out); i += workers {
				out[i] = deriveSender(i)
			}
		})
	}
	wg.Wait()
	return out
}

// receiverAddresses returns accounts that are only paid, so no key of theirs is needed.
func receiverAddresses() []common.Address {
	out := make([]common.Address, *receivers)
	for i := range out {
		h := seedOf("receiver", *shard, i)
		out[i] = common.BytesToAddress(h[:])
	}
	return out
}

type call struct {
	method string
	params []any
}

type reply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// post makes calls in one JSON-RPC batch and returns their replies in order.
func post(url string, calls []call) ([]reply, error) {
	type request struct {
		Version string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}
	requests := make([]request, len(calls))
	for i, c := range calls {
		requests[i] = request{"2.0", i, c.method, c.params}
	}
	resp, err := client.Post(url, "application/json", bytes.NewReader(must(json.Marshal(requests))))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var got []reply
	if err := json.Unmarshal(data, &got); err != nil {
		return nil, fmt.Errorf("%s: %.200s", resp.Status, data)
	}
	out := make([]reply, len(calls))
	for _, r := range got {
		if r.ID < 0 || r.ID >= len(out) {
			return nil, fmt.Errorf("reply to unknown request %d", r.ID)
		}
		out[r.ID] = r
	}
	return out, nil
}

func syncNonces(url string, accounts []*account) error {
	var calls []call
	var asked []*account
	for _, a := range accounts {
		if !a.known {
			calls = append(calls, call{"eth_getTransactionCount", []any{a.address, "pending"}})
			asked = append(asked, a)
		}
	}
	if len(calls) == 0 {
		return nil
	}
	replies, err := post(url, calls)
	if err != nil {
		return err
	}
	for i, r := range replies {
		if r.Error != nil {
			return fmt.Errorf("nonce: %s", r.Error.Message)
		}
		var nonce hexutil.Uint64
		if err := json.Unmarshal(r.Result, &nonce); err != nil {
			return err
		}
		asked[i].nonce, asked[i].known = uint64(nonce), true
	}
	return nil
}

// next returns the sender's next submission, how many transactions it holds and the hash of its last one.
func (a *account) next(pay func() common.Address) (hexutil.Bytes, int, common.Hash) {
	txs := make([]*abevm.PQTx, *pqBatch)
	for i := range txs {
		to := pay()
		txs[i] = a.tx(i, to, big.NewInt(1), nil, 21_000)
	}
	return a.sign(txs)
}

// tx returns the account's i-th next transaction, which spends gas besides its share of the authentication.
func (a *account) tx(i int, to common.Address, value *big.Int, data []byte, gas uint64) *abevm.PQTx {
	return &abevm.PQTx{ChainID: big.NewInt(*chainID), Nonce: a.nonce + uint64(i), GasTipCap: tip, GasFeeCap: feeCap, //nolint:gosec // non-negative
		Gas: gas + 1_000, To: &to, Value: value, Data: data, Sender: a.address}
}

// sign returns the submission of txs, how many there are and the hash of the last one.
func (a *account) sign(txs []*abevm.PQTx) (hexutil.Bytes, int, common.Hash) {
	// The first transaction pays for the signature and one leaf per member.
	scheme := pqScheme()
	signatureGas := scheme.VerifyGas + 16*uint64(scheme.SignatureSize()) //nolint:gosec // positive.
	txs[0].Gas += signatureGas + 6_500 + 600*uint64(len(txs))
	if len(txs) == 1 {
		raw := must(abevm.SignPQTx(txs[0], a.pqKey))
		return hexutil.Bytes(raw), 1, raw.Hash()
	}
	raw := must(abevm.SignPQBatch(txs, a.pqKey))
	return hexutil.Bytes(raw), len(txs), txs[len(txs)-1].Encode().Hash()
}

// group is the senders one request submits for, all through one validator.
type group struct {
	mu       sync.Mutex
	endpoint string
	senders  []*account
}

func (g *group) send(pay func() common.Address, sample func(common.Hash, time.Time)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := syncNonces(g.endpoint, g.senders); err != nil {
		stats.fail(len(g.senders)**pqBatch, err.Error())
		return
	}
	calls := make([]call, len(g.senders))
	counts := make([]int, len(g.senders))
	last := make([]common.Hash, len(g.senders))
	total := 0
	for i, a := range g.senders {
		var raw hexutil.Bytes
		raw, counts[i], last[i] = a.next(pay)
		calls[i] = call{"eth_sendRawTransaction", []any{raw}}
		total += counts[i]
	}
	start := time.Now()
	stats.sent.Add(int64(total))
	replies, err := post(g.endpoint, calls)
	if err != nil {
		stats.fail(total, err.Error())
		for _, a := range g.senders {
			a.known = false
		}
		return
	}
	for i, r := range replies {
		if r.Error != nil {
			stats.fail(counts[i], r.Error.Message)
			g.senders[i].known = false
			continue
		}
		stats.accepted.Add(int64(counts[i]))
		g.senders[i].nonce += uint64(counts[i]) //nolint:gosec // non-negative
	}
	if replies[0].Error == nil {
		sample(last[0], start)
	}
}

// latencies measures how long sampled transactions take to have a receipt at a full node.
type latencies struct {
	urls   []string
	next   atomic.Int64
	due    atomic.Int64
	mu     sync.Mutex
	window []time.Duration
	step   []time.Duration
	lost   int
}

func (l *latencies) sample(hash common.Hash, sent time.Time) {
	if len(l.urls) == 0 {
		return
	}
	due := l.due.Load()
	if sent.UnixNano() < due || !l.due.CompareAndSwap(due, sent.UnixNano()+int64(1e9 / *sampleRate)) {
		return
	}
	url := l.urls[l.next.Add(1)%int64(len(l.urls))]
	go func() {
		for time.Since(sent) < time.Minute {
			replies, err := post(url, []call{{"eth_getTransactionReceipt", []any{hash}}})
			if err == nil && replies[0].Error == nil && len(replies[0].Result) > 0 && string(replies[0].Result) != "null" {
				l.mu.Lock()
				defer l.mu.Unlock()
				l.window = append(l.window, time.Since(sent))
				l.step = append(l.step, time.Since(sent))
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lost++
	}()
}

func summary(d []time.Duration) string {
	if len(d) == 0 {
		return "n=0"
	}
	d = slices.Clone(d)
	slices.Sort(d)
	at := func(q float64) int64 { return d[int(q*float64(len(d)-1))].Milliseconds() }
	return fmt.Sprintf("n=%d p50=%d p90=%d p99=%d max=%d", len(d), at(.5), at(.9), at(.99), at(1))
}

func (l *latencies) report(steps bool) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if steps {
		s := summary(l.step) + fmt.Sprintf(" lost=%d", l.lost)
		l.step, l.lost = nil, 0
		return s
	}
	s := summary(l.window)
	l.window = nil
	return s
}

func urls() []string {
	if !strings.Contains(*endpoints, "{i}") {
		return strings.Split(*endpoints, ",")
	}
	out := make([]string, *validators)
	for i := range out {
		out[i] = strings.ReplaceAll(*endpoints, "{i}", fmt.Sprint(i))
	}
	return out
}

type step struct {
	tps  float64
	hold time.Duration
}

func parseSteps() []step {
	var out []step
	for s := range strings.SplitSeq(*stepsFlag, ",") {
		rate, hold, _ := strings.Cut(s, ":")
		var st step
		must(fmt.Sscan(rate, &st.tps))
		st.hold = must(time.ParseDuration(hold))
		out = append(out, st)
	}
	return out
}

func waitForStart() {
	if wait := time.Until(time.Unix(*startAt, 0)); *startAt > 0 && wait > 0 {
		time.Sleep(wait)
	}
}

func run() {
	accounts := deriveSenders()
	paid := receiverAddresses()
	var nextPaid atomic.Uint64
	pay := func() common.Address { return paid[nextPaid.Add(1)%uint64(len(paid))] }
	eps := urls()
	var groups []*group
	for i := 0; i+*perRequest <= len(accounts); i += *perRequest {
		groups = append(groups, &group{endpoint: eps[(len(groups)*(*shards)+*shard)%len(eps)], senders: accounts[i : i+*perRequest]})
	}
	lat := &latencies{}
	if *readers != "" {
		lat.urls = strings.Split(*readers, ",")
	}
	log.Printf("shard %d/%d: %d senders in %d groups, %d per signature", *shard, *shards, len(accounts), len(groups), *pqBatch)
	waitForStart()
	go func() {
		var last [4]int64
		for range time.Tick(10 * time.Second) {
			now := [4]int64{stats.sent.Load(), stats.accepted.Load(), stats.refused.Load(), stats.skipped.Load()}
			msg := ""
			if e := stats.lastErr.Swap(nil); e != nil {
				msg = *e
			}
			log.Printf("sent/s=%d accepted/s=%d refused/s=%d skipped/s=%d e2e-ms %s err=%.160s", (now[0]-last[0])/10,
				(now[1]-last[1])/10, (now[2]-last[2])/10, (now[3]-last[3])/10, lat.report(false), msg)
			last = now
		}
	}()
	work := make(chan *group)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) * 16 {
		wg.Go(func() {
			for g := range work {
				g.send(pay, lat.sample)
			}
		})
	}
	next := 0
	txs := int64(*perRequest * *pqBatch)
	for _, s := range parseSteps() {
		every := time.Duration(float64(time.Second) * float64(txs) * float64(*shards) / s.tps)
		at, end := time.Now(), time.Now().Add(s.hold)
		before := [3]int64{stats.accepted.Load(), stats.refused.Load(), stats.skipped.Load()}
		for at.Before(end) {
			time.Sleep(time.Until(at))
			// Never build a backlog: a tick that finds no idle sender is dropped.
			select {
			case work <- groups[next%len(groups)]:
				next++
			case <-time.After(every):
				stats.skipped.Add(txs)
			}
			at = at.Add(every)
			if behind := time.Since(at); behind > time.Second {
				stats.skipped.Add(txs * int64(behind/every))
				at = time.Now()
			}
		}
		log.Printf("STEP tps=%.0f seconds=%.0f accepted=%d refused=%d skipped=%d e2e-ms %s", s.tps, s.hold.Seconds(), stats.accepted.Load()-before[0],
			stats.refused.Load()-before[1], stats.skipped.Load()-before[2], lat.report(true))
	}
	close(work)
	wg.Wait()
}

// setup has the shard's root create and fund its senders and pay its receivers, then checks that all exist.
func setup() {
	const batch, batches = abevm.MaxPQBatch, 4
	url := urls()[*shard%len(urls())]
	accounts, paid := deriveSenders(), receiverAddresses()
	total := len(accounts) + len(paid)
	waitForStart()
	root := derive("root", *shard, 0)
	amount := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	// task returns the root's transaction at nonce n: its nonce is how many tasks are done.
	task := func(i int) *abevm.PQTx {
		n := int(root.nonce) + i //nolint:gosec // bounded by total.
		if n < len(accounts) {
			return root.tx(i, abevm.PQRegistry, amount, append([]byte{pqScheme().ID}, accounts[n].public()...), 1_100_000)
		}
		return root.tx(i, paid[n-len(accounts)], big.NewInt(1), nil, 21_000)
	}
	for {
		root.known = false
		if err := syncNonces(url, []*account{root}); err != nil {
			log.Print("retry: ", err)
			time.Sleep(time.Second)
			continue
		}
		if int(root.nonce) >= total { //nolint:gosec // bounded by total.
			// A block at its gas limit drops transactions, after which the pending nonce falls back.
			if committed := committedNonce(url, root.address); committed >= uint64(total) { //nolint:gosec // positive.
				break
			}
			time.Sleep(time.Second)
			continue
		}
		var calls []call
		for range batches {
			txs := make([]*abevm.PQTx, min(batch, total-int(root.nonce))) //nolint:gosec // bounded by total.
			for i := range txs {
				txs[i] = task(i)
			}
			if len(txs) == 0 {
				break
			}
			raw, n, _ := root.sign(txs)
			calls = append(calls, call{"eth_sendRawTransaction", []any{raw}})
			root.nonce += uint64(n) //nolint:gosec // positive.
		}
		if _, err := post(url, calls); err != nil {
			log.Print("retry: ", err)
			time.Sleep(time.Second)
		}
	}
	if missing := unbound(url, accounts); len(missing) > 0 {
		log.Fatalf("%d senders were not created", len(missing))
	}
	log.Printf("ready: %d senders created, %d receivers paid", len(accounts), len(paid))
}

// deploy has the root of shard 0 create the contract whose creation code is hex on stdin, and prints its address.
func deploy() {
	url, root := urls()[0], derive("root", 0, 0)
	code := must(hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(must(io.ReadAll(os.Stdin)))), "0x")))
	if err := syncNonces(url, []*account{root}); err != nil {
		log.Fatal(err)
	}
	tx := root.tx(0, common.Address{}, new(big.Int), code, 15_000_000)
	tx.To = nil
	raw, _, _ := root.sign([]*abevm.PQTx{tx})
	replies := must(post(url, []call{{"eth_sendRawTransaction", []any{raw}}}))
	if replies[0].Error != nil {
		log.Fatal(replies[0].Error.Message)
	}
	address := crypto.CreateAddress(root.address, root.nonce)
	for range 60 {
		var deployed hexutil.Bytes
		got, err := post(url, []call{{"eth_getCode", []any{address, "latest"}}})
		if err == nil && got[0].Error == nil && json.Unmarshal(got[0].Result, &deployed) == nil && len(deployed) > 0 {
			fmt.Println(address)
			return
		}
		time.Sleep(time.Second)
	}
	log.Fatalf("no contract at %s", address)
}

func committedNonce(url string, address common.Address) uint64 {
	replies, err := post(url, []call{{"eth_getTransactionCount", []any{address, "latest"}}})
	var nonce hexutil.Uint64
	if err != nil || replies[0].Error != nil || json.Unmarshal(replies[0].Result, &nonce) != nil {
		return 0
	}
	return uint64(nonce)
}

// unbound returns the accounts without a PQ key in committed state.
func unbound(url string, accounts []*account) []*account {
	var out []*account
	for chunk := range slices.Chunk(accounts, 100) {
		calls := make([]call, len(chunk))
		for i, a := range chunk {
			calls[i] = call{"eth_getStorageAt", []any{abevm.PQRegistry, common.BytesToHash(a.address[:]), "latest"}}
		}
		replies, err := post(url, calls)
		for i, a := range chunk {
			var slot common.Hash
			if err != nil || replies[i].Error != nil || json.Unmarshal(replies[i].Result, &slot) != nil || slot == (common.Hash{}) {
				out = append(out, a)
			}
		}
	}
	return out
}

type genesisEntry struct {
	Balance string                      `json:"balance,omitempty"`
	Nonce   string                      `json:"nonce,omitempty"`
	Code    hexutil.Bytes               `json:"code,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

// contractDeployer is the creator of the contracts in genesis.
var contractDeployer = common.HexToAddress("0x00000000000000000000000000000000636f6e74")

// genesisContract returns the contract that contractDeployer's transaction at nonce creates by running code. The
// constructor may write only its own storage.
func genesisContract(code []byte, nonce uint64) (common.Address, genesisEntry, error) {
	db, err := state.New(ethtypes.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		return common.Address{}, genesisEntry{}, err
	}
	db.SetNonce(contractDeployer, nonce, tracing.NonceChangeUnspecified)
	written := map[common.Hash]bool{}
	var foreign error
	tracer := &tracing.Hooks{OnOpcode: func(_ uint64, op byte, _, _ uint64, scope tracing.OpContext, _ []byte, _ int, _ error) {
		switch vm.OpCode(op) {
		case vm.SSTORE:
			stack := scope.StackData()
			written[stack[len(stack)-1].Bytes32()] = true
		case vm.CALL, vm.CALLCODE, vm.DELEGATECALL, vm.CREATE, vm.CREATE2:
			foreign = fmt.Errorf("the constructor uses %s", vm.OpCode(op))
		}
	}}
	runtimeCode, address, _, err := evmruntime.Create(code, &evmruntime.Config{Origin: contractDeployer, State: db, EVMConfig: vm.Config{Tracer: tracer}})
	if err = errors.Join(err, foreign); err != nil {
		return common.Address{}, genesisEntry{}, err
	}
	storage := map[common.Hash]common.Hash{}
	for slot := range written {
		if value := db.GetState(address, slot); value != (common.Hash{}) {
			storage[slot] = value
		}
	}
	return address, genesisEntry{Nonce: "0x1", Code: runtimeCode, Storage: storage}, nil
}

// printGenesis prints the evm_alloc of the PQ registry, every shard's root, which has a PQ key, and the contracts.
func printGenesis() {
	alloc, bindings := map[common.Address]genesisEntry{}, map[common.Hash]common.Hash{}
	for i, file := range strings.FieldsFunc(*contracts, func(r rune) bool { return r == ',' }) {
		code := must(hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(string(must(os.ReadFile(file)))), "0x"))) //nolint:gosec // the operator names the file.
		address, contract, err := genesisContract(code, uint64(i))                                                   //nolint:gosec // non-negative
		if err != nil {
			log.Fatalf("%s: %v", file, err)
		}
		alloc[address] = contract
		log.Printf("contract %s address=%s codeHash=%s", file, address, crypto.Keccak256Hash(contract.Code))
	}
	for s := range *shards {
		root := derive("root", s, 0)
		id, code := abevm.PQGenesisKey(root.public())
		alloc[root.address] = genesisEntry{Balance: "0x33b2e3c9fd0803ce8000000"}
		alloc[id] = genesisEntry{Nonce: "0x1", Code: code}
		bindings[abevm.PQKeySlot(root.address)] = common.BytesToHash(id[:])
	}
	alloc[abevm.PQRegistry] = genesisEntry{Nonce: "0x1", Code: abevm.PQRegistryCode(), Storage: bindings}
	must(0, json.NewEncoder(os.Stdout).Encode(alloc))
}

// printValidatorKey reads a priv_validator_key.json from stdin and prints what genesis and the certificate
// directory hold for the validator. Its root key is not kept, so this is for test networks only.
func printValidatorKey() {
	var file struct {
		PrivKey struct {
			Value string `json:"value"`
		} `json:"priv_key"`
	}
	must(0, json.NewDecoder(os.Stdin).Decode(&file))
	key := atypes.SecretKeyFromED25519(must(ed25519.SecretKeyFromSecretBytes(must(base64.StdEncoding.DecodeString(file.PrivKey.Value)))))
	root, rootPublic, err := atypes.GeneratePQRoot()
	if err != nil {
		log.Fatal(err)
	}
	cert := must(atypes.NewPQCert(root, key.Public(), 0, key.PQPublicKey(pqScheme())))
	must(0, json.NewEncoder(os.Stdout).Encode(map[string]any{"validator_key": key.Public(), "pq_root_key": hexutil.Bytes(rootPublic),
		"pq_cert_file": hex.EncodeToString(key.Public().Bytes()) + ".hex", "pq_cert": hex.EncodeToString(cert.Encode())}))
}

func main() {
	flag.Parse()
	switch *mode {
	case "genesis":
		printGenesis()
	case "validator-key":
		printValidatorKey()
	case "setup":
		setup()
	case "deploy":
		deploy()
	case "pq":
		run()
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
}
