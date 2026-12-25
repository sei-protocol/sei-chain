// Command giga-pqload drives native transfers at a Giga network, signed with ML-DSA-44 in batches or with
// secp256k1, and measures how long they take to be readable from a full node. It is benchmark-only.
//
// Run it from --shards pods. "genesis" prints the accounts to fund at genesis, "setup" funds each shard's
// accounts from them and binds the senders' PQ keys, and "pq" or "classical" sends the load.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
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

	"github.com/cloudflare/circl/sign/mldsa/mldsa44"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

var (
	mode       = flag.String("mode", "pq", "genesis, validator-key, setup, pq or classical")
	endpoints  = flag.String("endpoints", "", "comma-separated EVM RPC URLs to send to; {i} expands to one per validator")
	readers    = flag.String("readers", "", "comma-separated full node EVM RPC URLs latency is measured at")
	validators = flag.Int("validators", 40, "")
	seed       = flag.String("seed", "giga-pq", "")
	shard      = flag.Int("shard", 0, "")
	shards     = flag.Int("shards", 40, "")
	senders    = flag.Int("senders", 8000, "sending accounts of each shard")
	receivers  = flag.Int("receivers", 12000, "receiving accounts of each shard, paid in turn")
	pqBatch    = flag.Int("pq-batch", 16, "transactions one PQ signature covers")
	perRequest = flag.Int("per-request", 4, "senders per JSON-RPC request")
	stepsFlag  = flag.String("steps", "1000:1m", "whole-run tps:duration, comma-separated")
	chainID    = flag.Int64("chain-id", 713950, "")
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
	key     *ecdsa.PrivateKey
	address common.Address
	pqKey   *mldsa44.PrivateKey
	nonce   uint64
	known   bool
}

func derive(kind string, shard, index int) *account {
	var at [16]byte
	binary.BigEndian.PutUint64(at[:8], uint64(shard)) //nolint:gosec // non-negative
	binary.BigEndian.PutUint64(at[8:], uint64(index)) //nolint:gosec // non-negative
	key := must(crypto.ToECDSA(crypto.Keccak256([]byte(kind), []byte(*seed), at[:])))
	return &account{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}
}

func deriveAll(kind string, n int, pq bool) []*account {
	out := make([]*account, n)
	var wg sync.WaitGroup
	workers := runtime.GOMAXPROCS(0)
	for w := range workers {
		wg.Go(func() {
			for i := w; i < n; i += workers {
				out[i] = derive(kind, *shard, i)
				if pq {
					_, out[i].pqKey = mldsa44.NewKeyFromSeed((*[32]byte)(crypto.Keccak256([]byte("pq"), out[i].address[:])))
				}
			}
		})
	}
	wg.Wait()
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

func (a *account) classical(to common.Address, value *big.Int, data []byte, gas uint64) (hexutil.Bytes, common.Hash) {
	id := big.NewInt(*chainID)
	tx := must(ethtypes.SignNewTx(a.key, ethtypes.LatestSignerForChainID(id), &ethtypes.DynamicFeeTx{ChainID: id, Nonce: a.nonce,
		GasTipCap: tip, GasFeeCap: feeCap, Gas: gas, To: &to, Value: value, Data: data}))
	return must(tx.MarshalBinary()), tx.Hash()
}

// next returns the sender's next submission, how many transactions it holds and the hash of its last one.
func (a *account) next(pay func() common.Address) (hexutil.Bytes, int, common.Hash) {
	if *mode == "classical" {
		raw, hash := a.classical(pay(), big.NewInt(1), nil, 21_000)
		return raw, 1, hash
	}
	txs := make([]*abevm.PQTx, *pqBatch)
	for i := range txs {
		to := pay()
		txs[i] = &abevm.PQTx{ChainID: big.NewInt(*chainID), Nonce: a.nonce + uint64(i), GasTipCap: tip, GasFeeCap: feeCap, //nolint:gosec // non-negative
			Gas: 22_000, To: &to, Value: big.NewInt(1), Sender: a.address}
	}
	// The first transaction pays for the signature and one leaf per member.
	txs[0].Gas = 21_000 + 95_000 + 600*uint64(len(txs)) //nolint:gosec // non-negative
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
	accounts := deriveAll("sender", *senders, *mode == "pq")
	paid := make([]common.Address, 0, *receivers)
	for _, a := range deriveAll("receiver", *receivers, false) {
		paid = append(paid, a.address)
	}
	var nextPaid atomic.Uint64
	pay := func() common.Address { return paid[nextPaid.Add(1)%uint64(len(paid))] }
	perSender := *pqBatch
	if *mode == "classical" {
		perSender = 1
	}
	eps := urls()
	var groups []*group
	for i := 0; i+*perRequest <= len(accounts); i += *perRequest {
		groups = append(groups, &group{endpoint: eps[(len(groups)*(*shards)+*shard)%len(eps)], senders: accounts[i : i+*perRequest]})
	}
	lat := &latencies{}
	if *readers != "" {
		lat.urls = strings.Split(*readers, ",")
	}
	log.Printf("shard %d/%d: %d senders in %d groups, mode %s, %d per signature", *shard, *shards, len(accounts), len(groups), *mode, perSender)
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
	txs := int64(*perRequest * perSender)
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

// setup funds the shard's accounts from its root, binds its senders' PQ keys, and checks all of it.
func setup() {
	url := urls()[*shard%len(urls())]
	accounts := deriveAll("sender", *senders, true)
	all := slices.Concat(accounts, deriveAll("receiver", *receivers, false))
	waitForStart()
	root := derive("root", *shard, 0)
	amount := new(big.Int).Mul(big.NewInt(100), big.NewInt(1e18))
	for done := 0; done < len(all); {
		if err := syncNonces(url, []*account{root}); err != nil {
			log.Print("retry: ", err)
			time.Sleep(time.Second)
			continue
		}
		// The root's nonce is how many accounts it has paid.
		done = int(root.nonce) //nolint:gosec // bounded by the account count.
		unpaid := all[min(done, len(all)):min(done+100, len(all))]
		calls := make([]call, 0, len(unpaid))
		for _, a := range unpaid {
			raw, _ := root.classical(a.address, amount, nil, 21_000)
			calls = append(calls, call{"eth_sendRawTransaction", []any{raw}})
			root.nonce++
		}
		root.known = false
		if len(calls) == 0 {
			break
		}
		if _, err := post(url, calls); err != nil {
			log.Print("retry: ", err)
		}
	}
	log.Print("paid ", len(all))
	pending := accounts
	for round := 0; len(pending) > 0; round++ {
		if round > 0 {
			time.Sleep(5 * time.Second)
		}
		for chunk := range slices.Chunk(pending, 50) {
			for _, a := range chunk {
				a.known = false
			}
			if err := syncNonces(url, chunk); err != nil {
				log.Print("retry: ", err)
				continue
			}
			var calls []call
			for _, a := range chunk {
				if a.nonce == 0 {
					raw, _ := a.classical(abevm.PQRegistry, new(big.Int), must(a.pqKey.Public().(*mldsa44.PublicKey).MarshalBinary()), 500_000)
					calls = append(calls, call{"eth_sendRawTransaction", []any{raw}})
				}
			}
			if len(calls) > 0 {
				if _, err := post(url, calls); err != nil {
					log.Print("retry: ", err)
				}
			}
		}
		time.Sleep(3 * time.Second)
		pending = unbound(url, pending)
		log.Printf("round %d: %d senders without a key", round, len(pending))
	}
	log.Printf("ready: %d senders bound, %d accounts paid", len(accounts), len(all))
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

// printGenesis prints the evm_alloc of the PQ registry and every shard's root.
func printGenesis() {
	type entry struct {
		Balance string        `json:"balance,omitempty"`
		Nonce   string        `json:"nonce,omitempty"`
		Code    hexutil.Bytes `json:"code,omitempty"`
	}
	alloc := map[common.Address]entry{abevm.PQRegistry: {Nonce: "0x1", Code: abevm.PQRegistryCode()}}
	for s := range *shards {
		alloc[derive("root", s, 0).address] = entry{Balance: "0x33b2e3c9fd0803ce8000000"}
	}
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
	cert := must(atypes.NewPQCert(root, key.Public(), 0, key.PQPublicKey()))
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
	case "pq", "classical":
		run()
	default:
		log.Fatalf("unknown mode %q", *mode)
	}
}
