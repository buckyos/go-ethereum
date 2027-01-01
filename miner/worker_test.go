// Copyright 2018 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package miner

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/internal/usdb"
	"github.com/ethereum/go-ethereum/params"
)

const (
	// testCode is the testing contract binary code which will initialises some
	// variables in constructor
	testCode = "0x60806040527fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff0060005534801561003457600080fd5b5060fc806100436000396000f3fe6080604052348015600f57600080fd5b506004361060325760003560e01c80630c4dae8814603757806398a213cf146053575b600080fd5b603d607e565b6040518082815260200191505060405180910390f35b607c60048036036020811015606757600080fd5b81019080803590602001909291905050506084565b005b60005481565b806000819055507fe9e44f9f7da8c559de847a3232b57364adc0354f15a2cd8dc636d54396f9587a6000546040518082815260200191505060405180910390a15056fea265627a7a723058208ae31d9424f2d0bc2a3da1a5dd659db2d71ec322a17db8f87e19e209e3a1ff4a64736f6c634300050a0032"

	// testGas is the gas required for contract deployment.
	testGas = 144109
)

var (
	// Test chain configurations
	testTxPoolConfig  core.TxPoolConfig
	ethashChainConfig *params.ChainConfig
	cliqueChainConfig *params.ChainConfig

	// Test accounts
	testBankKey, _  = crypto.GenerateKey()
	testBankAddress = crypto.PubkeyToAddress(testBankKey.PublicKey)
	testBankFunds   = big.NewInt(1000000000000000000)

	testUserKey, _  = crypto.GenerateKey()
	testUserAddress = crypto.PubkeyToAddress(testUserKey.PublicKey)

	// Test transactions
	pendingTxs []*types.Transaction
	newTxs     []*types.Transaction

	testConfig = &Config{
		Recommit: time.Second,
		GasCeil:  params.GenesisGasLimit,
	}
)

func init() {
	testTxPoolConfig = core.DefaultTxPoolConfig
	testTxPoolConfig.Journal = ""
	ethashChainConfig = new(params.ChainConfig)
	*ethashChainConfig = *params.TestChainConfig
	cliqueChainConfig = new(params.ChainConfig)
	*cliqueChainConfig = *params.TestChainConfig
	cliqueChainConfig.Clique = &params.CliqueConfig{
		Period: 10,
		Epoch:  30000,
	}

	signer := types.LatestSigner(params.TestChainConfig)
	tx1 := types.MustSignNewTx(testBankKey, signer, &types.AccessListTx{
		ChainID:  params.TestChainConfig.ChainID,
		Nonce:    0,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	pendingTxs = append(pendingTxs, tx1)

	tx2 := types.MustSignNewTx(testBankKey, signer, &types.LegacyTx{
		Nonce:    1,
		To:       &testUserAddress,
		Value:    big.NewInt(1000),
		Gas:      params.TxGas,
		GasPrice: big.NewInt(params.InitialBaseFee),
	})
	newTxs = append(newTxs, tx2)

	rand.Seed(time.Now().UnixNano())
}

// testWorkerBackend implements worker.Backend interfaces and wraps all information needed during the testing.
type testWorkerBackend struct {
	db         ethdb.Database
	txPool     *core.TxPool
	chain      *core.BlockChain
	genesis    *core.Genesis
	uncleBlock *types.Block
}

func newTestWorkerBackend(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, n int) *testWorkerBackend {
	var gspec = core.Genesis{
		Config: chainConfig,
		Alloc:  core.GenesisAlloc{testBankAddress: {Balance: testBankFunds}},
	}

	switch e := engine.(type) {
	case *clique.Clique:
		gspec.ExtraData = make([]byte, 32+common.AddressLength+crypto.SignatureLength)
		copy(gspec.ExtraData[32:32+common.AddressLength], testBankAddress.Bytes())
		e.Authorize(testBankAddress, func(account accounts.Account, s string, data []byte) ([]byte, error) {
			return crypto.Sign(crypto.Keccak256(data), testBankKey)
		})
	case *ethash.Ethash:
	default:
		t.Fatalf("unexpected consensus engine type: %T", engine)
	}
	genesis := gspec.MustCommit(db)

	chain, _ := core.NewBlockChain(db, &core.CacheConfig{TrieDirtyDisabled: true}, gspec.Config, engine, vm.Config{}, nil, nil)
	txpool := core.NewTxPool(testTxPoolConfig, chainConfig, chain)

	// Generate a small n-block chain and an uncle block for it
	if n > 0 {
		blocks, _ := core.GenerateChain(chainConfig, genesis, engine, db, n, func(i int, gen *core.BlockGen) {
			gen.SetCoinbase(testBankAddress)
		})
		if _, err := chain.InsertChain(blocks); err != nil {
			t.Fatalf("failed to insert origin chain: %v", err)
		}
	}
	parent := genesis
	if n > 0 {
		parent = chain.GetBlockByHash(chain.CurrentBlock().ParentHash())
	}
	blocks, _ := core.GenerateChain(chainConfig, parent, engine, db, 1, func(i int, gen *core.BlockGen) {
		gen.SetCoinbase(testUserAddress)
	})

	return &testWorkerBackend{
		db:         db,
		chain:      chain,
		txPool:     txpool,
		genesis:    &gspec,
		uncleBlock: blocks[0],
	}
}

func (b *testWorkerBackend) BlockChain() *core.BlockChain { return b.chain }
func (b *testWorkerBackend) TxPool() *core.TxPool         { return b.txPool }
func (b *testWorkerBackend) StateAtBlock(block *types.Block, reexec uint64, base *state.StateDB, checkLive bool, preferDisk bool) (statedb *state.StateDB, err error) {
	return nil, errors.New("not supported")
}

func (b *testWorkerBackend) newRandomUncle() *types.Block {
	var parent *types.Block
	cur := b.chain.CurrentBlock()
	if cur.NumberU64() == 0 {
		parent = b.chain.Genesis()
	} else {
		parent = b.chain.GetBlockByHash(b.chain.CurrentBlock().ParentHash())
	}
	blocks, _ := core.GenerateChain(b.chain.Config(), parent, b.chain.Engine(), b.db, 1, func(i int, gen *core.BlockGen) {
		var addr = make([]byte, common.AddressLength)
		rand.Read(addr)
		gen.SetCoinbase(common.BytesToAddress(addr))
	})
	return blocks[0]
}

func (b *testWorkerBackend) newRandomTx(creation bool) *types.Transaction {
	var tx *types.Transaction
	gasPrice := big.NewInt(10 * params.InitialBaseFee)
	if creation {
		tx, _ = types.SignTx(types.NewContractCreation(b.txPool.Nonce(testBankAddress), big.NewInt(0), testGas, gasPrice, common.FromHex(testCode)), types.HomesteadSigner{}, testBankKey)
	} else {
		tx, _ = types.SignTx(types.NewTransaction(b.txPool.Nonce(testBankAddress), testUserAddress, big.NewInt(1000), params.TxGas, gasPrice, nil), types.HomesteadSigner{}, testBankKey)
	}
	return tx
}

func newTestWorker(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, db ethdb.Database, blocks int) (*worker, *testWorkerBackend) {
	backend := newTestWorkerBackend(t, chainConfig, engine, db, blocks)
	backend.txPool.AddLocals(pendingTxs)
	w := newWorker(testConfig, chainConfig, engine, backend, new(event.TypeMux), nil, false)
	w.setEtherbase(testBankAddress)
	return w, backend
}

func TestUSDBDurabilityHaltRequiresReopen(t *testing.T) {
	w := &worker{running: 1, startCh: make(chan struct{}, 1), durabilityHaltCh: make(chan struct{}, 1)}
	w.haltDurability()
	w.stop()
	w.start()
	if w.isRunning() || len(w.startCh) != 0 || len(w.durabilityHaltCh) != 1 {
		t.Fatal("durability failure must interrupt sealing and prevent automatic resume")
	}
}

type stubPayloadBuilder struct {
	diagnostics  usdb.MinerBuildStatus
	payload      []byte
	recipient    common.Address
	err          error
	stateErr     error
	stateChanged bool
	stateChecks  int32
	blockNumber  uint64
	parentExtra  []byte
	usdbMain     common.Address
}

func (s *stubPayloadBuilder) BuildCurrentPayload(_ context.Context, blockNumber uint64, parentExtra []byte, usdbMain common.Address) (*usdb.BuiltProfileSelector, error) {
	s.blockNumber = blockNumber
	s.parentExtra = append([]byte(nil), parentExtra...)
	s.usdbMain = usdbMain
	if s.err != nil {
		return nil, s.err
	}
	return &usdb.BuiltProfileSelector{
		Payload:         append([]byte(nil), s.payload...),
		Diagnostics:     s.diagnostics.Copy(),
		RewardRecipient: s.recipient,
	}, nil
}

func (s *stubPayloadBuilder) HasSystemStateChanged(context.Context) (bool, error) {
	atomic.AddInt32(&s.stateChecks, 1)
	return s.stateChanged, s.stateErr
}

func (s *stubPayloadBuilder) Close() {}

func testWorkerUSDBChainConfig() *params.ChainConfig {
	config := *params.AllEthashProtocolChanges
	config.USDB = &params.USDBConsensusConfig{
		BTCNetworkID:         "btc-regtest",
		BTCIndexOriginHeight: 1,
		Activations: []params.USDBConsensusActivation{{
			BTCActivationRegistryID: usdb.BTCRegtestMinerPassV2RegistryID,
			BTCAnchorMaxAgeBlocks:   params.USDBDevelopmentBTCAnchorMaxAgeBlocks,
			Versions: params.USDBConsensusVersions{
				PayloadVersion:          usdb.ProfileSelectorPayloadVersionV1,
				BTCAnchorPolicyVersion:  usdb.BTCAnchorPolicyVersionV1,
				DifficultyPolicyVersion: usdb.DifficultyPolicyVersionV1,
			},
		}},
	}
	return &config
}

func TestGenerateBlockAndImportEthash(t *testing.T) {
	testGenerateBlockAndImport(t, false)
}

func TestPrepareWorkUsesUsdbPayloadBuilderExtra(t *testing.T) {
	// Opaque builder payloads test forwarding only; use a full consensus stub.
	w, _ := newTestWorker(t, testWorkerUSDBChainConfig(), ethash.NewFullFaker(), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	payload := bytes.Repeat([]byte{0xab}, usdb.ProfileSelectorPayloadV1Size)
	builder := &stubPayloadBuilder{payload: payload}
	w.usdbPayloadBuilder = builder
	w.setExtra([]byte("static-extra"))

	env, err := w.prepareWork(&generateParams{
		timestamp: uint64(time.Now().Unix()) + 1,
		coinbase:  testBankAddress,
		noExtra:   true,
	})
	if err != nil {
		t.Fatalf("prepareWork failed: %v", err)
	}
	if !bytes.Equal(env.header.Extra, payload) {
		t.Fatalf("unexpected header extra: have %x want %x", env.header.Extra, payload)
	}
	if builder.blockNumber != 1 {
		t.Fatalf("builder received block number %d, want 1", builder.blockNumber)
	}
	if len(builder.parentExtra) != 0 {
		t.Fatalf("builder received unexpected genesis parent extra: %x", builder.parentExtra)
	}
	if builder.usdbMain != testBankAddress {
		t.Fatalf("builder received usdb_main %s, want %s", builder.usdbMain, testBankAddress)
	}
}

func TestPrepareInitialUSDBWorkUsesConfiguredEtherbase(t *testing.T) {
	chainConfig := testWorkerUSDBChainConfig()
	engine := ethash.NewFullFaker()
	backend := newTestWorkerBackend(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	config := *testConfig
	config.Etherbase = testBankAddress
	w := newWorker(&config, chainConfig, engine, backend, new(event.TypeMux), nil, false)
	defer w.close()

	builder := &stubPayloadBuilder{payload: bytes.Repeat([]byte{0xab}, usdb.ProfileSelectorPayloadV1Size)}
	w.usdbPayloadBuilder = builder
	env, err := w.prepareWork(&generateParams{
		timestamp: uint64(time.Now().Unix()) + 1,
	})
	if err != nil {
		t.Fatalf("prepare initial USDB work failed: %v", err)
	}
	defer env.discard()
	if builder.usdbMain != testBankAddress {
		t.Fatalf("initial work used usdb_main %s, want configured etherbase %s", builder.usdbMain, testBankAddress)
	}
}

func TestResolveHeaderProfileForwardsParentSelector(t *testing.T) {
	parentExtra := []byte{0x01, 0x02, 0x03}
	builder := &stubPayloadBuilder{
		payload: bytes.Repeat([]byte{0xab}, usdb.ProfileSelectorPayloadV1Size),
	}
	w := &worker{chainConfig: testWorkerUSDBChainConfig()}
	if _, _, err := w.resolveHeaderProfile(
		context.Background(),
		builder,
		nil,
		nil,
		big.NewInt(2),
		parentExtra,
		testBankAddress,
	); err != nil {
		t.Fatalf("resolve profile: %v", err)
	}
	if !bytes.Equal(builder.parentExtra, parentExtra) {
		t.Fatalf("builder received parent extra %x, want %x", builder.parentExtra, parentExtra)
	}
}

func TestPrepareWorkUsesUSDBProfileRewardRecipient(t *testing.T) {
	config := testWorkerUSDBChainConfig()
	versions := &config.USDB.Activations[0].Versions
	versions.RewardRuleVersion = usdb.RewardRuleVersionV1
	versions.CoinbaseEmissionPolicyVersion = usdb.CoinbaseEmissionPolicyVersionV1
	versions.CollaborationEfficiencyPolicyVersion = usdb.CollaborationEfficiencyPolicyVersionV1
	versions.PricePolicyVersion = usdb.PricePolicyVersionV1
	w, _ := newTestWorker(t, config, ethash.NewFullFaker(), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	rewardRecipient := common.HexToAddress("0x0000000000000000000000000000000000007777")
	w.usdbPayloadBuilder = &stubPayloadBuilder{
		payload:     bytes.Repeat([]byte{0xab}, usdb.ProfileSelectorPayloadV1Size),
		recipient:   rewardRecipient,
		diagnostics: usdb.MinerBuildStatus{Stage: "validated", PassID: "historical-test-pass"},
	}
	env, err := w.prepareWork(&generateParams{
		timestamp: uint64(time.Now().Unix()) + 1,
		coinbase:  testBankAddress,
	})
	if err != nil {
		t.Fatalf("prepareWork failed: %v", err)
	}
	if env.usdbBuild == nil || env.copy().usdbBuild.PassID != "historical-test-pass" {
		t.Fatal("work lost builder diagnostics")
	}
	if env.header.Coinbase != rewardRecipient || env.coinbase != rewardRecipient {
		t.Fatalf(
			"USDB reward recipient was not applied to header and fee context: header=%s env=%s",
			env.header.Coinbase,
			env.coinbase,
		)
	}
	if env.header.UncleHash != types.EmptyUncleHash {
		t.Fatalf("reward v1 header did not use empty uncle hash: %s", env.header.UncleHash)
	}
}

func TestPrepareWorkBeforeUsdbActivationKeepsStaticExtra(t *testing.T) {
	config := testWorkerUSDBChainConfig()
	config.USDB.Activations[0].Block = 10
	w, _ := newTestWorker(t, config, ethash.NewFaker(), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	builder := &stubPayloadBuilder{payload: bytes.Repeat([]byte{0xab}, usdb.ProfileSelectorPayloadV1Size)}
	w.usdbPayloadBuilder = builder
	w.usdbPayloadBuilderErr = errors.New("must not be observed before activation")
	w.setExtra([]byte("static-extra"))

	env, err := w.prepareWork(&generateParams{
		timestamp: uint64(time.Now().Unix()) + 1,
		coinbase:  testBankAddress,
	})
	if err != nil {
		t.Fatalf("pre-activation work failed: %v", err)
	}
	if !bytes.Equal(env.header.Extra, []byte("static-extra")) {
		t.Fatalf("unexpected pre-activation extra: %x", env.header.Extra)
	}
	if builder.blockNumber != 0 {
		t.Fatalf("pre-activation work called profile builder for block %d", builder.blockNumber)
	}
}

func TestPrepareWorkStopsWhenUsdbProfileIsUnavailable(t *testing.T) {
	w, _ := newTestWorker(t, testWorkerUSDBChainConfig(), ethash.NewFaker(), rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	unavailable := errors.New("current usdb profile unavailable")
	w.usdbPayloadBuilder = &stubPayloadBuilder{err: unavailable}
	w.usdbPayloadBuilderErr = nil
	if _, err := w.prepareWork(&generateParams{
		timestamp: uint64(time.Now().Unix()) + 1,
		coinbase:  testBankAddress,
	}); !errors.Is(err, unavailable) {
		t.Fatalf("expected unavailable profile error, got %v", err)
	}
}

func TestUSDBWorkFailureRequestsRetryUntilRecovery(t *testing.T) {
	w := &worker{chainConfig: testWorkerUSDBChainConfig()}
	if w.shouldRecommitWork() {
		t.Fatal("fresh worker unexpectedly requested recommit")
	}

	unavailable := errors.New("current BTC stable state unavailable")
	w.markUSDBWorkBuildFailure(unavailable)
	if !w.shouldRecommitWork() {
		t.Fatal("USDB work failure did not request periodic retry")
	}
	w.markUSDBWorkBuildSuccess()
	if w.shouldRecommitWork() {
		t.Fatal("successful USDB work build did not clear periodic retry")
	}

	nonUSDBConfig := *params.AllEthashProtocolChanges
	nonUSDBConfig.USDB = nil
	nonUSDBWorker := &worker{chainConfig: &nonUSDBConfig}
	nonUSDBWorker.markUSDBWorkBuildFailure(unavailable)
	if nonUSDBWorker.shouldRecommitWork() {
		t.Fatal("non-USDB work failure enabled external-state retry")
	}
	atomic.StoreInt32(&nonUSDBWorker.newTxs, 1)
	if !nonUSDBWorker.shouldRecommitWork() {
		t.Fatal("new transactions no longer request recommit")
	}
}

func TestUSDBWorkFailureTrackerSamplesAndReportsRecovery(t *testing.T) {
	var tracker usdbWorkFailureTracker
	startedAt := time.Unix(1_700_000_000, 0)
	wantLogs := map[uint64]bool{1: true, 2: true, 3: true, 4: true, 8: true}
	for attempt := uint64(1); attempt <= 9; attempt++ {
		report := tracker.recordFailure(startedAt.Add(time.Duration(attempt-1) * time.Second))
		if report.attempts != attempt || report.log != wantLogs[attempt] {
			t.Fatalf("unexpected failure report at attempt %d: %+v", attempt, report)
		}
	}
	if !tracker.shouldRetry() {
		t.Fatal("failure tracker did not request retry")
	}

	reminderAt := startedAt.Add(usdbWorkFailureReminderInterval + 8*time.Second)
	reminder := tracker.recordFailure(reminderAt)
	if reminder.attempts != 10 || !reminder.log {
		t.Fatalf("prolonged outage did not emit reminder: %+v", reminder)
	}
	recoveryAt := reminderAt.Add(2 * time.Second)
	recovery, ok := tracker.recordSuccess(recoveryAt)
	if !ok || recovery.attempts != 10 || recovery.unavailableFor != usdbWorkFailureReminderInterval+10*time.Second {
		t.Fatalf("unexpected recovery report: ok=%v report=%+v", ok, recovery)
	}
	if tracker.shouldRetry() {
		t.Fatal("recovery did not clear retry state")
	}
	if _, ok := tracker.recordSuccess(recoveryAt); ok {
		t.Fatal("duplicate success reported a second recovery")
	}
}

func TestUSDBWorkFailureTrackerIsConcurrent(t *testing.T) {
	var (
		tracker usdbWorkFailureTracker
		wg      sync.WaitGroup
	)
	now := time.Unix(1_700_000_000, 0)
	const failures = 128
	wg.Add(failures)
	for i := 0; i < failures; i++ {
		go func() {
			defer wg.Done()
			tracker.recordFailure(now)
		}()
	}
	wg.Wait()
	recovery, ok := tracker.recordSuccess(now)
	if !ok || recovery.attempts != failures {
		t.Fatalf("concurrent failures were not counted exactly: ok=%v report=%+v", ok, recovery)
	}
}

func TestPollUSDBSystemStateRequestsCoalescedRefresh(t *testing.T) {
	builder := &stubPayloadBuilder{stateChanged: true}
	w := &worker{
		chainConfig:        testWorkerUSDBChainConfig(),
		usdbPayloadBuilder: builder,
		usdbStateChangeCh:  make(chan struct{}, 1),
	}
	w.pollUSDBSystemState()
	w.pollUSDBSystemState()
	if checks := atomic.LoadInt32(&builder.stateChecks); checks != 2 {
		t.Fatalf("unexpected system-state poll count: %d", checks)
	}
	if len(w.usdbStateChangeCh) != 1 {
		t.Fatalf("state refresh notifications were not coalesced: %d", len(w.usdbStateChangeCh))
	}
}

func TestUSDBSystemStateLoopPollsOnlyWhileMining(t *testing.T) {
	builder := &stubPayloadBuilder{stateChanged: true}
	w := &worker{
		chainConfig:        testWorkerUSDBChainConfig(),
		usdbPayloadBuilder: builder,
		usdbStateChangeCh:  make(chan struct{}, 1),
		exitCh:             make(chan struct{}),
	}
	w.wg.Add(1)
	go w.usdbSystemStateLoop(5 * time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	if checks := atomic.LoadInt32(&builder.stateChecks); checks != 0 {
		close(w.exitCh)
		w.wg.Wait()
		t.Fatalf("stopped miner polled system state %d times", checks)
	}

	atomic.StoreInt32(&w.running, 1)
	select {
	case <-w.usdbStateChangeCh:
	case <-time.After(time.Second):
		close(w.exitCh)
		w.wg.Wait()
		t.Fatal("running miner did not receive system-state refresh notification")
	}
	close(w.exitCh)
	w.wg.Wait()
}

func TestPollUSDBSystemStateSkipsUnchangedAndRetriesErrors(t *testing.T) {
	builder := &stubPayloadBuilder{}
	w := &worker{
		chainConfig:        testWorkerUSDBChainConfig(),
		usdbPayloadBuilder: builder,
		usdbStateChangeCh:  make(chan struct{}, 1),
	}
	w.pollUSDBSystemState()
	if len(w.usdbStateChangeCh) != 0 || w.shouldRecommitWork() {
		t.Fatal("unchanged system state requested work refresh")
	}

	builder.stateErr = errors.New("system state unavailable")
	w.pollUSDBSystemState()
	if len(w.usdbStateChangeCh) != 1 {
		t.Fatal("monitor error did not request a full work rebuild")
	}
	if !w.shouldRecommitWork() {
		t.Fatal("monitor error did not enable periodic recovery")
	}
}

func TestGenerateBlockAndImportClique(t *testing.T) {
	testGenerateBlockAndImport(t, true)
}

func testGenerateBlockAndImport(t *testing.T, isClique bool) {
	var (
		engine      consensus.Engine
		chainConfig *params.ChainConfig
		db          = rawdb.NewMemoryDatabase()
	)
	if isClique {
		chainConfig = params.AllCliqueProtocolChanges
		chainConfig.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
		engine = clique.New(chainConfig.Clique, db)
	} else {
		chainConfig = params.AllEthashProtocolChanges
		engine = ethash.NewFaker()
	}

	chainConfig.LondonBlock = big.NewInt(0)
	w, b := newTestWorker(t, chainConfig, engine, db, 0)
	defer w.close()

	// This test chain imports the mined blocks.
	db2 := rawdb.NewMemoryDatabase()
	b.genesis.MustCommit(db2)
	chain, _ := core.NewBlockChain(db2, nil, b.chain.Config(), engine, vm.Config{}, nil, nil)
	defer chain.Stop()

	// Ignore empty commit here for less noise.
	w.skipSealHook = func(task *task) bool {
		return len(task.receipts) == 0
	}

	// Wait for mined blocks.
	sub := w.mux.Subscribe(core.NewMinedBlockEvent{})
	defer sub.Unsubscribe()

	// Start mining!
	w.start()

	for i := 0; i < 5; i++ {
		b.txPool.AddLocal(b.newRandomTx(true))
		b.txPool.AddLocal(b.newRandomTx(false))
		w.postSideBlock(core.ChainSideEvent{Block: b.newRandomUncle()})
		w.postSideBlock(core.ChainSideEvent{Block: b.newRandomUncle()})

		select {
		case ev := <-sub.Chan():
			block := ev.Data.(core.NewMinedBlockEvent).Block
			if _, err := chain.InsertChain([]*types.Block{block}); err != nil {
				t.Fatalf("failed to insert new mined block %d: %v", block.NumberU64(), err)
			}
		case <-time.After(3 * time.Second): // Worker needs 1s to include new changes.
			t.Fatalf("timeout")
		}
	}
}

func TestEmptyWorkEthash(t *testing.T) {
	testEmptyWork(t, ethashChainConfig, ethash.NewFaker())
}
func TestEmptyWorkClique(t *testing.T) {
	testEmptyWork(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testEmptyWork(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	defer engine.Close()

	w, _ := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var (
		taskIndex int
		taskCh    = make(chan struct{}, 2)
	)
	checkEqual := func(t *testing.T, task *task, index int) {
		// The first empty work without any txs included
		receiptLen, balance := 0, big.NewInt(0)
		if index == 1 {
			// The second full work with 1 tx included
			receiptLen, balance = 1, big.NewInt(1000)
		}
		if len(task.receipts) != receiptLen {
			t.Fatalf("receipt number mismatch: have %d, want %d", len(task.receipts), receiptLen)
		}
		if task.state.GetBalance(testUserAddress).Cmp(balance) != 0 {
			t.Fatalf("account balance mismatch: have %d, want %d", task.state.GetBalance(testUserAddress), balance)
		}
	}
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 1 {
			checkEqual(t, task, taskIndex)
			taskIndex += 1
			taskCh <- struct{}{}
		}
	}
	w.skipSealHook = func(task *task) bool { return true }
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	w.start() // Start mining!
	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(3 * time.Second).C:
			t.Error("new task timeout")
		}
	}
}

func TestStreamUncleBlock(t *testing.T) {
	ethash := ethash.NewFaker()
	defer ethash.Close()

	w, b := newTestWorker(t, ethashChainConfig, ethash, rawdb.NewMemoryDatabase(), 1)
	defer w.close()

	var taskCh = make(chan struct{})

	taskIndex := 0
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 2 {
			// The first task is an empty task, the second
			// one has 1 pending tx, the third one has 1 tx
			// and 1 uncle.
			if taskIndex == 2 {
				have := task.block.Header().UncleHash
				want := types.CalcUncleHash([]*types.Header{b.uncleBlock.Header()})
				if have != want {
					t.Errorf("uncle hash mismatch: have %s, want %s", have.Hex(), want.Hex())
				}
			}
			taskCh <- struct{}{}
			taskIndex += 1
		}
	}
	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	w.start()

	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(time.Second).C:
			t.Error("new task timeout")
		}
	}

	w.postSideBlock(core.ChainSideEvent{Block: b.uncleBlock})

	select {
	case <-taskCh:
	case <-time.NewTimer(time.Second).C:
		t.Error("new task timeout")
	}
}

func TestRegenerateMiningBlockEthash(t *testing.T) {
	testRegenerateMiningBlock(t, ethashChainConfig, ethash.NewFaker())
}

func TestRegenerateMiningBlockClique(t *testing.T) {
	testRegenerateMiningBlock(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testRegenerateMiningBlock(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	defer engine.Close()

	w, b := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	var taskCh = make(chan struct{}, 3)

	taskIndex := 0
	w.newTaskHook = func(task *task) {
		if task.block.NumberU64() == 1 {
			// The first task is an empty task, the second
			// one has 1 pending tx, the third one has 2 txs
			if taskIndex == 2 {
				receiptLen, balance := 2, big.NewInt(2000)
				if len(task.receipts) != receiptLen {
					t.Errorf("receipt number mismatch: have %d, want %d", len(task.receipts), receiptLen)
				}
				if task.state.GetBalance(testUserAddress).Cmp(balance) != 0 {
					t.Errorf("account balance mismatch: have %d, want %d", task.state.GetBalance(testUserAddress), balance)
				}
			}
			taskCh <- struct{}{}
			taskIndex += 1
		}
	}
	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}

	w.start()
	// Ignore the first two works
	for i := 0; i < 2; i += 1 {
		select {
		case <-taskCh:
		case <-time.NewTimer(time.Second).C:
			t.Error("new task timeout")
		}
	}
	b.txPool.AddLocals(newTxs)
	time.Sleep(time.Second)

	select {
	case <-taskCh:
	case <-time.NewTimer(time.Second).C:
		t.Error("new task timeout")
	}
}

func TestAdjustIntervalEthash(t *testing.T) {
	testAdjustInterval(t, ethashChainConfig, ethash.NewFaker())
}

func TestAdjustIntervalClique(t *testing.T) {
	testAdjustInterval(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()))
}

func testAdjustInterval(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine) {
	defer engine.Close()

	w, _ := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	var (
		progress = make(chan struct{}, 10)
		result   = make([]float64, 0, 10)
		index    = 0
		start    uint32
	)
	w.resubmitHook = func(minInterval time.Duration, recommitInterval time.Duration) {
		// Short circuit if interval checking hasn't started.
		if atomic.LoadUint32(&start) == 0 {
			return
		}
		var wantMinInterval, wantRecommitInterval time.Duration

		switch index {
		case 0:
			wantMinInterval, wantRecommitInterval = 3*time.Second, 3*time.Second
		case 1:
			origin := float64(3 * time.Second.Nanoseconds())
			estimate := origin*(1-intervalAdjustRatio) + intervalAdjustRatio*(origin/0.8+intervalAdjustBias)
			wantMinInterval, wantRecommitInterval = 3*time.Second, time.Duration(estimate)*time.Nanosecond
		case 2:
			estimate := result[index-1]
			min := float64(3 * time.Second.Nanoseconds())
			estimate = estimate*(1-intervalAdjustRatio) + intervalAdjustRatio*(min-intervalAdjustBias)
			wantMinInterval, wantRecommitInterval = 3*time.Second, time.Duration(estimate)*time.Nanosecond
		case 3:
			wantMinInterval, wantRecommitInterval = time.Second, time.Second
		}

		// Check interval
		if minInterval != wantMinInterval {
			t.Errorf("resubmit min interval mismatch: have %v, want %v ", minInterval, wantMinInterval)
		}
		if recommitInterval != wantRecommitInterval {
			t.Errorf("resubmit interval mismatch: have %v, want %v", recommitInterval, wantRecommitInterval)
		}
		result = append(result, float64(recommitInterval.Nanoseconds()))
		index += 1
		progress <- struct{}{}
	}
	w.start()

	time.Sleep(time.Second) // Ensure two tasks have been submitted due to start opt
	atomic.StoreUint32(&start, 1)

	w.setRecommitInterval(3 * time.Second)
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.resubmitAdjustCh <- &intervalAdjust{inc: true, ratio: 0.8}
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.resubmitAdjustCh <- &intervalAdjust{inc: false}
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}

	w.setRecommitInterval(500 * time.Millisecond)
	select {
	case <-progress:
	case <-time.NewTimer(time.Second).C:
		t.Error("interval reset timeout")
	}
}

func TestGetSealingWorkEthash(t *testing.T) {
	testGetSealingWork(t, ethashChainConfig, ethash.NewFaker(), false)
}

func TestGetSealingWorkClique(t *testing.T) {
	testGetSealingWork(t, cliqueChainConfig, clique.New(cliqueChainConfig.Clique, rawdb.NewMemoryDatabase()), false)
}

func TestGetSealingWorkPostMerge(t *testing.T) {
	local := new(params.ChainConfig)
	*local = *ethashChainConfig
	local.TerminalTotalDifficulty = big.NewInt(0)
	testGetSealingWork(t, local, ethash.NewFaker(), true)
}

func testGetSealingWork(t *testing.T, chainConfig *params.ChainConfig, engine consensus.Engine, postMerge bool) {
	defer engine.Close()

	w, b := newTestWorker(t, chainConfig, engine, rawdb.NewMemoryDatabase(), 0)
	defer w.close()

	w.setExtra([]byte{0x01, 0x02})
	w.postSideBlock(core.ChainSideEvent{Block: b.uncleBlock})

	w.skipSealHook = func(task *task) bool {
		return true
	}
	w.fullTaskHook = func() {
		time.Sleep(100 * time.Millisecond)
	}
	timestamp := uint64(time.Now().Unix())
	assertBlock := func(block *types.Block, number uint64, coinbase common.Address, random common.Hash) {
		if block.Time() != timestamp {
			// Sometime the timestamp will be mutated if the timestamp
			// is even smaller than parent block's. It's OK.
			t.Logf("Invalid timestamp, want %d, get %d", timestamp, block.Time())
		}
		if len(block.Uncles()) != 0 {
			t.Error("Unexpected uncle block")
		}
		_, isClique := engine.(*clique.Clique)
		if !isClique {
			if len(block.Extra()) != 0 {
				t.Error("Unexpected extra field")
			}
			if block.Coinbase() != coinbase {
				t.Errorf("Unexpected coinbase got %x want %x", block.Coinbase(), coinbase)
			}
		} else {
			if block.Coinbase() != (common.Address{}) {
				t.Error("Unexpected coinbase")
			}
		}
		if !isClique {
			if block.MixDigest() != random {
				t.Error("Unexpected mix digest")
			}
		}
		if block.Nonce() != 0 {
			t.Error("Unexpected block nonce")
		}
		if block.NumberU64() != number {
			t.Errorf("Mismatched block number, want %d got %d", number, block.NumberU64())
		}
	}
	var cases = []struct {
		parent       common.Hash
		coinbase     common.Address
		random       common.Hash
		expectNumber uint64
		expectErr    bool
	}{
		{
			b.chain.Genesis().Hash(),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			uint64(1),
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.Address{},
			common.HexToHash("0xcafebabe"),
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			b.chain.CurrentBlock().Hash(),
			common.Address{},
			common.Hash{},
			b.chain.CurrentBlock().NumberU64() + 1,
			false,
		},
		{
			common.HexToHash("0xdeadbeef"),
			common.HexToAddress("0xdeadbeef"),
			common.HexToHash("0xcafebabe"),
			0,
			true,
		},
	}

	// This API should work even when the automatic sealing is not enabled
	for _, c := range cases {
		resChan, errChan, _ := w.getSealingBlock(c.parent, timestamp, c.coinbase, c.random, false)
		block := <-resChan
		err := <-errChan
		if c.expectErr {
			if err == nil {
				t.Error("Expect error but get nil")
			}
		} else {
			if err != nil {
				t.Errorf("Unexpected error %v", err)
			}
			assertBlock(block, c.expectNumber, c.coinbase, c.random)
		}
	}

	// This API should work even when the automatic sealing is enabled
	w.start()
	for _, c := range cases {
		resChan, errChan, _ := w.getSealingBlock(c.parent, timestamp, c.coinbase, c.random, false)
		block := <-resChan
		err := <-errChan
		if c.expectErr {
			if err == nil {
				t.Error("Expect error but get nil")
			}
		} else {
			if err != nil {
				t.Errorf("Unexpected error %v", err)
			}
			assertBlock(block, c.expectNumber, c.coinbase, c.random)
		}
	}
}
