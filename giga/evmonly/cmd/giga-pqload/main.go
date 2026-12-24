// Command giga-pqload drives native transfers at a Giga network, signed with ML-DSA-44 or secp256k1, from
// accounts funded ahead of the run. It is benchmark-only.
package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"os"
	"runtime"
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
)

type account struct {
	key     *ecdsa.PrivateKey
	address common.Address
	pqSeed  [32]byte
	nonce   uint64
	known   bool
}

// group is the accounts one JSON-RPC batch sends from, all through one validator.
type group struct {
	mu       sync.Mutex
	endpoint string
	accounts []*account
}

type step struct {
	tps  float64
	hold time.Duration
}

var (
	mode       = flag.String("mode", "pq", "pq, classical, register or deploy")
	endpoints  = flag.String("endpoints", "", "comma-separated EVM RPC URLs; {i} with --validators expands to one per validator")
	validators = flag.Int("validators", 40, "")
	seed       = flag.String("seed", "gpq-xfer", "")
	shard      = flag.Int("shard", 0, "")
	shards     = flag.Int("shards", 1, "")
	perShard   = flag.Int("per-shard", 4000, "accounts of one of the 40 funded shards; load shards split them")
	batch      = flag.Int("batch", 20, "transactions per JSON-RPC request")
	stepsFlag  = flag.String("steps", "1000:1m", "whole-run tps:duration, comma-separated")
	dataBytes  = flag.Int("data-bytes", 0, "random calldata of a classical transfer")
	recipients = flag.String("recipients", "funded", "funded: the shards' accounts at index per-shard and above, in turn; random: the same at random; fresh: a new account every time")
	funded     = flag.Int("funded-per-shard", 20000, "funded accounts in each of the 40 shards")
	registry   = flag.String("registry", "", "")
	chainID    = flag.Int64("chain-id", 713950, "")
	startAt    = flag.Int64("start-at", 0, "unix time every shard starts at")
	keyFile    = flag.String("key", "", "deployer key for --mode deploy")

	sent, accepted, refused, skipped atomic.Int64
	lastErr                          atomic.Pointer[string]
	client                           = &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 256, MaxConnsPerHost: 256}}
	feeCap                           = big.NewInt(1_000_000_000_000)
	tip                              = big.NewInt(1_000_000_000)
)

type rpcReply struct {
	ID     int             `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func post(url string, body []byte) ([]rpcReply, error) {
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var out []rpcReply
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("%s: %.200s", resp.Status, data)
	}
	return out, nil
}

func (g *group) nonces() error {
	var b strings.Builder
	b.WriteByte('[')
	n := 0
	for i, a := range g.accounts {
		if a.known {
			continue
		}
		if n > 0 {
			b.WriteByte(',')
		}
		n++
		fmt.Fprintf(&b, `{"jsonrpc":"2.0","id":%d,"method":"eth_getTransactionCount","params":["%s","pending"]}`, i, a.address.Hex())
	}
	if n == 0 {
		return nil
	}
	b.WriteByte(']')
	replies, err := post(g.endpoint, []byte(b.String()))
	if err != nil {
		return err
	}
	for _, r := range replies {
		if r.Error != nil {
			return fmt.Errorf("nonce: %s", r.Error.Message)
		}
		var v hexutil.Uint64
		if err := json.Unmarshal(r.Result, &v); err != nil {
			return err
		}
		g.accounts[r.ID].nonce, g.accounts[r.ID].known = uint64(v), true
	}
	return nil
}

// receivers are the accounts transfers go to, none of which sends. Empty sends each to a new account.
var (
	receivers    []common.Address
	nextReceiver atomic.Uint64
)

func (a *account) recipient() common.Address {
	if len(receivers) > 0 && *recipients == "funded" {
		return receivers[nextReceiver.Add(1)%uint64(len(receivers))]
	}
	var h [16]byte
	copy(h[:], a.address[:8])
	binary.BigEndian.PutUint64(h[8:], a.nonce)
	sum := crypto.Keccak256(h[:])
	if len(receivers) == 0 {
		return common.BytesToAddress(sum[12:])
	}
	return receivers[binary.BigEndian.Uint64(sum)%uint64(len(receivers))]
}

func (a *account) sign() ([]byte, error) {
	to := a.recipient()
	if *mode == "pq" {
		_, sk := mldsa44.NewKeyFromSeed(&a.pqSeed)
		return abevm.SignPQTx(&abevm.PQAuthTx{ChainID: big.NewInt(*chainID), Nonce: a.nonce, GasTipCap: tip, GasFeeCap: feeCap,
			Gas: 21_000 + 81_236, To: &to, Value: big.NewInt(1), Sender: a.address}, sk)
	}
	inner := &ethtypes.DynamicFeeTx{ChainID: big.NewInt(*chainID), Nonce: a.nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: 21_000, To: &to, Value: big.NewInt(1)}
	if *dataBytes > 0 {
		inner.Data = make([]byte, *dataBytes)
		_, _ = rand.Read(inner.Data)
		// EIP-7623's floor for calldata without zero bytes, a bound for calldata with some.
		inner.Gas = 21_000 + 40*uint64(len(inner.Data)) //nolint:gosec // non-negative
	}
	if *mode == "register" {
		pk, _ := mldsa44.NewKeyFromSeed(&a.pqSeed)
		data, err := pk.MarshalBinary()
		if err != nil {
			return nil, err
		}
		reg := common.HexToAddress(*registry)
		inner.To, inner.Value, inner.Data, inner.Gas = &reg, new(big.Int), data, 3_600_000
	}
	tx, err := ethtypes.SignNewTx(a.key, ethtypes.LatestSignerForChainID(inner.ChainID), inner)
	if err != nil {
		return nil, err
	}
	return tx.MarshalBinary()
}

func fail(err string) { lastErr.Store(&err) }

func (g *group) send() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.nonces(); err != nil {
		fail(err.Error())
		refused.Add(int64(len(g.accounts)))
		return
	}
	var b bytes.Buffer
	b.WriteByte('[')
	for i, a := range g.accounts {
		raw, err := a.sign()
		if err != nil {
			log.Fatal(err)
		}
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"jsonrpc":"2.0","id":%d,"method":"eth_sendRawTransaction","params":["%s"]}`, i, hexutil.Encode(raw))
	}
	b.WriteByte(']')
	sent.Add(int64(len(g.accounts)))
	replies, err := post(g.endpoint, b.Bytes())
	if err != nil {
		fail(err.Error())
		refused.Add(int64(len(g.accounts)))
		for _, a := range g.accounts {
			a.known = false
		}
		return
	}
	for _, r := range replies {
		if r.Error != nil {
			fail(r.Error.Message)
			refused.Add(1)
			g.accounts[r.ID].known = false
			continue
		}
		accepted.Add(1)
		g.accounts[r.ID].nonce++
	}
}

func derive(shard, index int) *account {
	var at [16]byte
	binary.BigEndian.PutUint64(at[:8], uint64(shard)) //nolint:gosec // non-negative
	binary.BigEndian.PutUint64(at[8:], uint64(index)) //nolint:gosec // non-negative
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("seiload/accounts/"), []byte(*seed), at[:]))
	if err != nil {
		log.Fatal(err)
	}
	a := &account{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}
	copy(a.pqSeed[:], crypto.Keccak256([]byte("pq"), a.address[:]))
	return a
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

func deploy() {
	raw, err := os.ReadFile(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	key, err := crypto.HexToECDSA(strings.TrimSpace(string(raw)))
	if err != nil {
		log.Fatal(err)
	}
	g := &group{endpoint: urls()[0], accounts: []*account{{key: key, address: crypto.PubkeyToAddress(key.PublicKey)}}}
	if err := g.nonces(); err != nil {
		log.Fatal(err)
	}
	code := abevm.PQRegistryCode()
	// PUSH2 len, DUP1, PUSH1 offset, PUSH0, CODECOPY, PUSH0, RETURN
	init := append([]byte{0x61, byte(len(code) >> 8), byte(len(code)), 0x80, 0x60, 0x0a, 0x5f, 0x39, 0x5f, 0xf3}, code...)
	a := g.accounts[0]
	tx, err := ethtypes.SignNewTx(key, ethtypes.LatestSignerForChainID(big.NewInt(*chainID)), &ethtypes.DynamicFeeTx{ChainID: big.NewInt(*chainID),
		Nonce: a.nonce, GasTipCap: tip, GasFeeCap: feeCap, Gas: 5_000_000, Data: init})
	if err != nil {
		log.Fatal(err)
	}
	enc, _ := tx.MarshalBinary()
	replies, err := post(g.endpoint, []byte(fmt.Sprintf(`[{"jsonrpc":"2.0","id":0,"method":"eth_sendRawTransaction","params":["%s"]}]`, hexutil.Encode(enc))))
	if err != nil || replies[0].Error != nil {
		log.Fatal(err, replies)
	}
	fmt.Println(crypto.CreateAddress(a.address, a.nonce).Hex(), len(code))
}

func parseSteps() []step {
	var out []step
	for _, s := range strings.Split(*stepsFlag, ",") {
		rate, hold, _ := strings.Cut(s, ":")
		var st step
		if _, err := fmt.Sscan(rate, &st.tps); err != nil {
			log.Fatal(err)
		}
		d, err := time.ParseDuration(hold)
		if err != nil {
			log.Fatal(err)
		}
		st.hold = d
		out = append(out, st)
	}
	return out
}

func main() {
	flag.Parse()
	if *mode == "deploy" {
		deploy()
		return
	}
	eps := urls()
	// The 40 funded shards' accounts, split over the load shards.
	var mine []*account
	for f := *shard; f < 40; f += *shards {
		for i := range *perShard {
			mine = append(mine, derive(f, i))
		}
	}
	if *recipients != "fresh" && *mode != "register" {
		for f := *shard; f < 40; f += *shards {
			for i := *perShard; i < *funded; i++ {
				receivers = append(receivers, derive(f, i).address)
			}
		}
	}
	groups := make([]*group, 0, len(mine) / *batch)
	for i := 0; i+*batch <= len(mine); i += *batch {
		groups = append(groups, &group{endpoint: eps[(len(groups)*(*shards)+*shard)%len(eps)], accounts: mine[i : i+*batch]})
	}
	log.Printf("shard %d/%d: %d accounts, %d groups, mode %s", *shard, *shards, len(mine), len(groups), *mode)
	if wait := time.Until(time.Unix(*startAt, 0)); *startAt > 0 && wait > 0 {
		time.Sleep(wait)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		var last [4]int64
		for t := range time.Tick(10 * time.Second) {
			now := [4]int64{sent.Load(), accepted.Load(), refused.Load(), skipped.Load()}
			msg := ""
			if e := lastErr.Swap(nil); e != nil {
				msg = *e
			}
			log.Printf("%s sent/s=%d accepted/s=%d refused/s=%d skipped/s=%d total=%d err=%.160s", t.Format("15:04:05"), (now[0]-last[0])/10,
				(now[1]-last[1])/10, (now[2]-last[2])/10, (now[3]-last[3])/10, now[1], msg)
			last = now
		}
	}()
	work := make(chan *group)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) * 16 {
		wg.Go(func() {
			for g := range work {
				g.send()
			}
		})
	}
	next := 0
	for _, s := range parseSteps() {
		every := time.Duration(float64(time.Second) * float64(*batch) * float64(*shards) / s.tps)
		at, end := time.Now(), time.Now().Add(s.hold)
		log.Printf("step %.0f tps for %s", s.tps, s.hold)
		for at.Before(end) {
			if *mode == "register" && next == len(groups) {
				break
			}
			time.Sleep(time.Until(at))
			// Never build a backlog: a tick that finds no idle sender is dropped.
			select {
			case work <- groups[next%len(groups)]:
				next++
			case <-time.After(every):
				skipped.Add(int64(*batch))
			}
			at = at.Add(every)
			if behind := time.Since(at); behind > time.Second {
				skipped.Add(int64(*batch) * int64(behind/every))
				at = time.Now()
			}
		}
	}
	close(work)
	wg.Wait()
	cancel()
	_ = ctx
	log.Printf("done: sent %d accepted %d refused %d skipped %d", sent.Load(), accepted.Load(), refused.Load(), skipped.Load())
}
