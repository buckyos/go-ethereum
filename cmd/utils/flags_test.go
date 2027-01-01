// Copyright 2019 The go-ethereum Authors
// This file is part of go-ethereum.
//
// go-ethereum is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// go-ethereum is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with go-ethereum. If not, see <http://www.gnu.org/licenses/>.

// Package utils contains internal helper functions for go-ethereum commands.
package utils

import (
	"flag"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/node"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/urfave/cli/v2"
)

func Test_SplitTagsFlag(t *testing.T) {
	tests := []struct {
		name string
		args string
		want map[string]string
	}{
		{
			"2 tags case",
			"host=localhost,bzzkey=123",
			map[string]string{
				"host":   "localhost",
				"bzzkey": "123",
			},
		},
		{
			"1 tag case",
			"host=localhost123",
			map[string]string{
				"host": "localhost123",
			},
		},
		{
			"empty case",
			"",
			map[string]string{},
		},
		{
			"garbage",
			"smth=smthelse=123",
			map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SplitTagsFlag(tt.args); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("splitTagsFlag() = %v, want %v", got, tt.want)
			}
		})
	}
}

func newCLIContext(t *testing.T, flagsList []cli.Flag, args ...string) *cli.Context {
	t.Helper()

	set := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, f := range flagsList {
		if err := f.Apply(set); err != nil {
			t.Fatalf("failed to apply flag %v: %v", f.Names(), err)
		}
	}
	if err := set.Parse(args); err != nil {
		t.Fatalf("failed to parse args %v: %v", args, err)
	}
	return cli.NewContext(cli.NewApp(), set, nil)
}

func TestBootstrapNodesKeepUnresolvedDNS(t *testing.T) {
	key := "1dd9d65c4552b5eb43d5ad55a2ee3f56c6cbc1c64a5c8d659f51fcd51bace24351232b8d7821617d2b29b54b81cdefb9b3e9c37d7fd5f63270bcc9e1a6f6a439"
	dns := "enode://" + key + "@offline.invalid:31303"
	ip := "enode://" + key + "@127.0.0.1:31303"
	for _, urls := range []string{dns, dns + "," + ip} {
		ctx := newCLIContext(t, []cli.Flag{BootnodesFlag}, "--bootnodes", urls)
		var cfg p2p.Config
		setBootstrapNodes(ctx, &cfg)
		setBootstrapNodesV5(ctx, &cfg)
		wantCount := len(SplitAndTrim(urls))
		if len(cfg.BootstrapNodes) != wantCount || len(cfg.BootstrapNodesV5) != wantCount {
			t.Fatal("DNS failure discarded a configured bootstrap node")
		}
		for _, nodes := range [][]*enode.Node{cfg.BootstrapNodes, cfg.BootstrapNodesV5} {
			if nodes[0].IP() != nil || nodes[0].Hostname() != "offline.invalid" || nodes[0].String() != dns {
				t.Fatalf("DNS bootstrap source was not retained: %s", nodes[0])
			}
		}
	}
}

func TestSetMinerAppliesUSDBFlags(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		MinerUSDBDurableHeadFlag,
		MinerUSDBIndexerRPCURLFlag,
		MinerUSDBIndexerTimeoutFlag,
	}, "--miner.usdb-durable-head", "--miner.usdb-indexer.rpcurl", "http://127.0.0.1:8548", "--miner.usdb-indexer.timeout", "4s")

	cfg := ethconfig.Defaults.Miner
	setMiner(ctx, &cfg)
	if !cfg.USDB.DurableHead || ethconfig.Defaults.Miner.USDB.DurableHead {
		t.Fatal("expected an opt-in durable head")
	}

	if cfg.USDB.IndexerRPCURL != "http://127.0.0.1:8548" {
		t.Fatalf("unexpected miner usdb-indexer rpc url: %s", cfg.USDB.IndexerRPCURL)
	}
	if cfg.USDB.IndexerQueryTimeout != 4*time.Second {
		t.Fatalf("unexpected miner usdb-indexer timeout: %s", cfg.USDB.IndexerQueryTimeout)
	}
}

func TestSetMinerAnchorGapPreservesDefaultAndExplicitZero(t *testing.T) {
	for _, test := range []struct {
		name    string
		initial uint32
		args    []string
		want    uint32
	}{
		{"default", ethconfig.Defaults.Miner.USDB.EffectiveAnchorGap(), nil, 2},
		{"toml zero", 0, nil, 0},
		{"toml override", 5, nil, 5},
		{"explicit zero", 2, []string{"--miner.usdb-anchor-gap", "0"}, 0},
		{"explicit one", 2, []string{"--miner.usdb-anchor-gap", "1"}, 1},
		{"height ceiling", 2, []string{"--miner.usdb-anchor-gap", "4294967295"}, 4294967295},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := ethconfig.Defaults.Miner
			if test.name != "default" {
				initial := test.initial
				cfg.USDB.AnchorGap = &initial
			}
			ctx := newCLIContext(t, []cli.Flag{MinerUSDBAnchorGapFlag}, test.args...)
			setMiner(ctx, &cfg)
			if cfg.USDB.EffectiveAnchorGap() != test.want {
				t.Fatalf("got=%d want=%d", cfg.USDB.EffectiveAnchorGap(), test.want)
			}
		})
	}
	for _, value := range []string{"-1", "1.5", "18446744073709551616"} {
		set := flag.NewFlagSet("invalid-gap", flag.ContinueOnError)
		if err := MinerUSDBAnchorGapFlag.Apply(set); err != nil {
			t.Fatal(err)
		}
		if err := set.Parse([]string{"--miner.usdb-anchor-gap", value}); err == nil {
			t.Fatalf("accepted %s", value)
		}
	}
}

func TestSetEthashAppliesUSDBFlags(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		EthashUSDBIndexerRPCURLFlag,
		EthashUSDBIndexerTimeoutFlag,
		FakePoWFlag,
		FakePoWDelayFlag,
	}, "--ethash.usdb-indexer.rpcurl", "http://127.0.0.1:18548", "--ethash.usdb-indexer.timeout", "6s", "--fakepow", "--fakepow.delay", "250ms")

	cfg := ethconfig.Defaults
	setEthash(ctx, &cfg)

	if cfg.Ethash.USDBIndexer.RPCURL != "http://127.0.0.1:18548" {
		t.Fatalf("unexpected ethash usdb-indexer rpc url: %s", cfg.Ethash.USDBIndexer.RPCURL)
	}
	if cfg.Ethash.USDBIndexer.QueryTimeout != 6*time.Second {
		t.Fatalf("unexpected ethash usdb-indexer timeout: %s", cfg.Ethash.USDBIndexer.QueryTimeout)
	}
	if cfg.Ethash.PowMode != ethash.ModeFake {
		t.Fatalf("fake-PoW flag did not reach the node ethash config: %d", cfg.Ethash.PowMode)
	}
	if cfg.Ethash.FakeSealDelay != 250*time.Millisecond {
		t.Fatalf("unexpected fake-PoW seal delay: %s", cfg.Ethash.FakeSealDelay)
	}
}

func TestSetEthashUSDBIndexerAppliesOfflineChainFlags(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		EthashUSDBIndexerRPCURLFlag,
		EthashUSDBIndexerTimeoutFlag,
	}, "--ethash.usdb-indexer.rpcurl", "http://127.0.0.1:28548", "--ethash.usdb-indexer.timeout", "7s")

	cfg := ethconfig.Defaults.Ethash
	setEthashUSDBIndexer(ctx, &cfg)

	if cfg.USDBIndexer.RPCURL != "http://127.0.0.1:28548" {
		t.Fatalf("unexpected offline-chain usdb-indexer rpc url: %s", cfg.USDBIndexer.RPCURL)
	}
	if cfg.USDBIndexer.QueryTimeout != 7*time.Second {
		t.Fatalf("unexpected offline-chain usdb-indexer timeout: %s", cfg.USDBIndexer.QueryTimeout)
	}
}

func TestMakeGenesisReturnsUSDBGenesis(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{USDBFlag}, "--usdb")

	genesis := MakeGenesis(ctx)
	if genesis == nil {
		t.Fatalf("expected usdb genesis")
	}
	if genesis.Config != params.USDBChainConfig {
		t.Fatalf("unexpected chain config: %#v", genesis.Config)
	}
	if want := core.DefaultUSDBGenesisBlock().ToBlock().Hash(); genesis.ToBlock().Hash() != want {
		t.Fatalf("unexpected usdb genesis hash: have %s want %s", genesis.ToBlock().Hash(), want)
	}
}

func TestSetNodeConfigAppliesUSDBDefaultP2PPort(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		USDBFlag,
		NodeKeyHexFlag,
		NodeKeyFileFlag,
		BootnodesFlag,
		ListenPortFlag,
		DiscoveryPortFlag,
		NATFlag,
		SyncModeFlag,
		LightServeFlag,
		LightMaxPeersFlag,
		MaxPeersFlag,
		MaxPendingPeersFlag,
		NoDiscoverFlag,
		DiscoveryV5Flag,
		NetrestrictFlag,
		DeveloperFlag,
	}, "--usdb")

	cfg := node.DefaultConfig
	SetNodeConfig(ctx, &cfg)

	wantListenAddr := fmt.Sprintf(":%d", usdbDefaultP2PPort)
	if cfg.P2P.ListenAddr != wantListenAddr {
		t.Fatalf("unexpected usdb default listen addr: %s", cfg.P2P.ListenAddr)
	}
	if cfg.P2P.DiscAddr != "" {
		t.Fatalf("unexpected usdb default discovery addr: %s", cfg.P2P.DiscAddr)
	}
}

func TestSetNodeConfigKeepsExplicitP2PPorts(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		USDBFlag,
		NodeKeyHexFlag,
		NodeKeyFileFlag,
		BootnodesFlag,
		ListenPortFlag,
		DiscoveryPortFlag,
		NATFlag,
		SyncModeFlag,
		LightServeFlag,
		LightMaxPeersFlag,
		MaxPeersFlag,
		MaxPendingPeersFlag,
		NoDiscoverFlag,
		DiscoveryV5Flag,
		NetrestrictFlag,
		DeveloperFlag,
	}, "--usdb", "--port", "32000", "--discovery.port", "32001")

	cfg := node.DefaultConfig
	SetNodeConfig(ctx, &cfg)

	if cfg.P2P.ListenAddr != ":32000" {
		t.Fatalf("unexpected explicit listen addr: %s", cfg.P2P.ListenAddr)
	}
	if cfg.P2P.DiscAddr != ":32001" {
		t.Fatalf("unexpected explicit discovery addr: %s", cfg.P2P.DiscAddr)
	}
}

func TestSetNodeConfigKeepsEthereumDefaultP2PPort(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		NodeKeyHexFlag,
		NodeKeyFileFlag,
		BootnodesFlag,
		ListenPortFlag,
		DiscoveryPortFlag,
		NATFlag,
		SyncModeFlag,
		LightServeFlag,
		LightMaxPeersFlag,
		MaxPeersFlag,
		MaxPendingPeersFlag,
		NoDiscoverFlag,
		DiscoveryV5Flag,
		NetrestrictFlag,
		DeveloperFlag,
	})

	cfg := node.DefaultConfig
	SetNodeConfig(ctx, &cfg)

	if cfg.P2P.ListenAddr != node.DefaultConfig.P2P.ListenAddr {
		t.Fatalf("unexpected ethereum default listen addr: %s", cfg.P2P.ListenAddr)
	}
	if cfg.P2P.DiscAddr != "" {
		t.Fatalf("unexpected ethereum default discovery addr: %s", cfg.P2P.DiscAddr)
	}
}

func TestSetNodeConfigKeepsConfigFileListenAddr(t *testing.T) {
	ctx := newCLIContext(t, []cli.Flag{
		USDBFlag,
	}, "--usdb")

	cfg := node.DefaultConfig
	cfg.P2P.ListenAddr = ":30303"
	cfg.P2PListenAddrConfigured = true
	SetNodeConfig(ctx, &cfg)

	if cfg.P2P.ListenAddr != ":30303" {
		t.Fatalf("unexpected configured listen addr override: %s", cfg.P2P.ListenAddr)
	}
}
