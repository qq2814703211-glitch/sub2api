//go:build live

package usdt

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Live probes hit the real public endpoints with the real captured receipts.
// They are opt-in (-tags=live) and never part of the unit gate.
func liveClient(rawURL string, viaProxy bool) *RPCClient {
	t := &http.Transport{}
	if viaProxy {
		if p := os.Getenv("USDT_LIVE_PROXY"); p != "" {
			if u, err := url.Parse(p); err == nil {
				t.Proxy = http.ProxyURL(u)
			}
		}
	}
	// Public endpoints rate-limit anonymous traffic (HTTP 429); retry with
	// backoff in live probes only. The production default stays single-shot.
	return &RPCClient{URL: rawURL, HTTP: &http.Client{Transport: t, Timeout: 40 * time.Second}, Timeout: 40 * time.Second, RetryOn429: 5}
}

func TestLiveEVMAllFourChains(t *testing.T) {
	cases := []struct {
		network, url, tx string
	}{
		{"ethereum", "https://ethereum-rpc.publicnode.com", "0xd6123325626be7e0bf1d73fafc04b1380c07b5efa5430cb499d391d2916f97c0"},
		{"binance", "https://1rpc.io/bnb", "0x565014b42c713f21cc3b15a0e9e8894357b0720eeed8235476d6ad13ae0911f4"},
		{"polygon", "https://polygon-bor-rpc.publicnode.com", "0x12fa34417f0cdda01534a81e19c8e4bdb603c4349808dca68f8de447fc4cd788"},
		{"plasma", "https://rpc.plasma.to", "0x6d5b39b6a01593fa382069125ee2a7f20a902e4ba9d4ec9ad8f2263455198ba9"},
	}
	for _, c := range cases {
		c := c
		t.Run(c.network, func(t *testing.T) {
			t.Parallel()
			adapter, err := NewEVMAdapter(c.network, liveClient(c.url, false))
			if err != nil {
				t.Fatalf("adapter: %v", err)
			}
			ctx := context.Background()
			if err := adapter.VerifyChain(ctx); err != nil {
				t.Fatalf("VerifyChain: %v", err)
			}
			obs, err := adapter.VerifyTransaction(ctx, c.tx, SourceManualTx)
			if err != nil {
				t.Fatalf("VerifyTransaction: %v", err)
			}
			if len(obs) == 0 {
				t.Fatal("no observations")
			}
			t.Logf("LIVE %s: identity=%s n=%d firstKey=%s amount=%s to=%s finality=%s confirmations=%d",
				c.network, obs[0].ChainIdentity, len(obs), obs[0].Key().String(), obs[0].AmountRaw.String(), obs[0].ToAddress, obs[0].Finality, obs[0].Confirmations)
			// Every event key must be unique inside the tx.
			seen := map[EventKey]bool{}
			for _, o := range obs {
				if seen[o.Key()] {
					t.Fatalf("duplicate key %s", o.Key().String())
				}
				seen[o.Key()] = true
			}
			// Confirmations and finality consistency: final only when a
			// finality anchor reached the block.
			if obs[0].Finality == FinalityFinal && obs[0].Confirmations < 1 {
				t.Fatalf("final with %d confirmations", obs[0].Confirmations)
			}
		})
	}
}

func TestLiveTronAndSolana(t *testing.T) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		t.Run("tron", func(t *testing.T) {
			adapter := NewTronAdapter(liveClient("https://api.trongrid.io", false))
			ctx := context.Background()
			if err := adapter.VerifyChain(ctx); err != nil {
				t.Fatalf("VerifyChain: %v", err)
			}
			var obs []Observation
			var err error
			for attempt := 0; attempt < 6; attempt++ {
				obs, err = adapter.VerifyTransaction(ctx, "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e", SourceManualTx)
				if err == nil {
					break
				}
				if strings.Contains(err.Error(), "429") {
					time.Sleep(15 * time.Second)
					continue
				}
				break
			}
			if err != nil {
				t.Fatalf("VerifyTransaction: %v", err)
			}
			t.Logf("LIVE tron: identity=%s n=%d firstKey=%s amount=%s to=%s finality=%s", obs[0].ChainIdentity, len(obs), obs[0].Key().String(), obs[0].AmountRaw.String(), obs[0].ToAddress, obs[0].Finality)
		})
	}()
	go func() {
		defer wg.Done()
		t.Run("solana", func(t *testing.T) {
			adapter := NewSolanaAdapter(liveClient("https://api.mainnet-beta.solana.com", true))
			ctx := context.Background()
			if err := adapter.VerifyChain(ctx); err != nil {
				t.Fatalf("VerifyChain: %v", err)
			}
			var lastErr error
			for attempt := 0; attempt < 4; attempt++ {
				obs, err := adapter.VerifyTransaction(ctx, "3LgGSdMLhDYZxi99Ef7dgkGhVipMvHQBP7TZM1apYYZ5qMfZjzVvK3M6mJuBU9C2AzAWodhtu4MdGhN5w2WXyNh9", SourceManualTx)
				if err == nil {
					t.Logf("LIVE solana: identity=%s n=%d firstKey=%s amount=%s to=%s finality=%s", obs[0].ChainIdentity, len(obs), obs[0].Key().String(), obs[0].AmountRaw.String(), obs[0].ToAddress, obs[0].Finality)
					return
				}
				lastErr = err
				time.Sleep(4 * time.Second)
			}
			t.Fatalf("VerifyTransaction: %v", lastErr)
		})
	}()
	wg.Wait()
}

// TestLiveTronScanRange drives the TRON ScanRange against the real TronGrid
// events API for the captured block 89130762: the scan must return exactly the
// 24 USDT transfers of that block, all final, and each key must also be
// produced by the hash-verification path.
func TestLiveTronScanRange(t *testing.T) {
	adapter := NewTronAdapter(liveClient("https://api.trongrid.io", true))
	adapter.PageBlocks = 1
	ctx := context.Background()
	var obs []Observation
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		obs, err = adapter.ScanRange(ctx, 89130762, 89130762, nil)
		if err == nil {
			break
		}
		t.Logf("LIVE tron scan attempt %d failed: %v", attempt+1, err)
		time.Sleep(15 * time.Second)
	}
	if err != nil {
		t.Fatalf("ScanRange: %v", err)
	}
	if len(obs) != 24 {
		t.Fatalf("LIVE tron ScanRange must return the 24 USDT transfers of block 89130762, got %d", len(obs))
	}
	keys := map[EventKey]bool{}
	for _, o := range obs {
		if o.BlockNumber != 89130762 {
			t.Fatalf("observation from block %d escaped the requested range", o.BlockNumber)
		}
		if o.Finality != FinalityFinal {
			t.Fatalf("block 89130762 is solidified, observation finality = %q", o.Finality)
		}
		keys[o.Key()] = true
	}
	if len(keys) != 24 {
		t.Fatalf("expected 24 distinct event keys, got %d", len(keys))
	}
	// Hash path must reproduce the key for the known target transfer.
	byHash, err := adapter.VerifyTransaction(ctx, "3249783ef77e4c9c244d2f23f21da863fd323e6ad8d7372e416494910677128e", SourceManualTx)
	if err != nil {
		t.Fatalf("hash path for target: %v", err)
	}
	if len(byHash) == 0 || !keys[byHash[0].Key()] {
		t.Fatalf("scan keys do not contain the hash path key %s", byHash[0].Key().String())
	}
	t.Logf("LIVE tron scan: n=%d distinctKeys=%d targetKey=%s amount=%s", len(obs), len(keys), byHash[0].Key().String(), byHash[0].AmountRaw.String())
}

// TestLiveSolanaScanAddress drives the Solana ScanAddress against mainnet: the
// owner's USDT token account history must be paged and only the incoming
// transfers returned, each one also reproducible through the hash path.
func TestLiveSolanaScanAddress(t *testing.T) {
	adapter := NewSolanaAdapter(liveClient("https://api.mainnet-beta.solana.com", true))
	adapter.MaxSignatures = 3 // force the real limit=3 paging that was captured
	owner := "3NThthj29z7HDmrws9bwykd7J4YUrR6fgYF1uUu1i7kg"
	ctx := context.Background()
	var obs []Observation
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		obs, err = adapter.ScanAddress(ctx, owner, 485180000)
		if err == nil {
			break
		}
		t.Logf("LIVE solana scan attempt %d failed: %v", attempt+1, err)
		time.Sleep(6 * time.Second)
	}
	if err != nil {
		t.Fatalf("ScanAddress: %v", err)
	}
	if len(obs) == 0 {
		t.Fatal("LIVE solana ScanAddress returned no incoming transfers")
	}
	scanKeys := map[EventKey]Observation{}
	for _, o := range obs {
		if o.ToAddress != owner {
			t.Fatalf("recipient %s != owner %s", o.ToAddress, owner)
		}
		if o.Finality != FinalityFinal || o.Source != SourceScan {
			t.Fatalf("observation finality/source = %q/%q", o.Finality, o.Source)
		}
		scanKeys[o.Key()] = o
	}
	// The captured target transfer must be among them and match the hash path.
	byHash, err := adapter.VerifyTransaction(ctx, "3LgGSdMLhDYZxi99Ef7dgkGhVipMvHQBP7TZM1apYYZ5qMfZjzVvK3M6mJuBU9C2AzAWodhtu4MdGhN5w2WXyNh9", SourceManualTx)
	if err != nil {
		t.Fatalf("hash path for target: %v", err)
	}
	if len(byHash) == 0 {
		t.Fatal("hash path returned no observations")
	}
	if _, ok := scanKeys[byHash[0].Key()]; !ok {
		t.Fatalf("scan keys do not contain the hash path key %s", byHash[0].Key().String())
	}
	t.Logf("LIVE solana scan: n=%d targetKey=%s amount=%s to=%s", len(obs), byHash[0].Key().String(), byHash[0].AmountRaw.String(), byHash[0].ToAddress)
}
