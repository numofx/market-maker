package onchainbook

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/numofx/market-maker/internal/exchange"
)

// The real Preflight must stop before it touches a curve or registers a maker if v3 limits
// cannot be installed. Main starts the first update cycle only after Preflight returns.
func TestPreflightLimitsGateQuoteSetup(t *testing.T) {
	a, err := loadABIs()
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey() // local test key, never a production signer
	if err != nil {
		t.Fatal(err)
	}
	signer := exchange.NewLocalSigner(key)
	book := common.HexToAddress("0x01")
	subAccounts := common.HexToAddress("0x02")
	engine := common.HexToAddress("0x03")
	future := common.HexToAddress("0x04")
	cash := common.HexToAddress("0x05")
	index := common.HexToAddress("0x06")
	forward := common.HexToAddress("0x07")
	reference := common.HexToAddress("0x08")
	pack := func(contract abi.ABI, name string, args ...any) string {
		t.Helper()
		encoded, err := contract.Methods[name].Outputs.Pack(args...)
		if err != nil {
			t.Error(err)
			return "0x"
		}
		return hexutil.Encode(encoded)
	}
	selector := func(contract abi.ABI, name string) string { return hexutil.Encode(contract.Methods[name].ID) }
	maxAllowance := new(big.Int).Lsh(big.NewInt(1), 255)
	answers := map[string]string{
		selector(a.bookV1, "markets"): pack(a.bookV1, "markets", future, engine, big.NewInt(1), uint64(1_796_049_000),
			uint64(1_796_045_400), common.Address{}, big.NewInt(1e12), big.NewInt(1e15), big.NewInt(0),
			uint32(60), uint32(3600), uint16(10), true),
		selector(a.subAccounts, "ownerOf"):                pack(a.subAccounts, "ownerOf", signer.Address()),
		selector(a.subAccounts, "manager"):                pack(a.subAccounts, "manager", engine),
		selector(a.book, "makerAllowed"):                  pack(a.book, "makerAllowed", true),
		selector(a.engine, "cashAsset"):                   pack(a.engine, "cashAsset", cash),
		selector(a.subAccounts, "positiveAssetAllowance"): pack(a.subAccounts, "positiveAssetAllowance", maxAllowance),
		selector(a.subAccounts, "negativeAssetAllowance"): pack(a.subAccounts, "negativeAssetAllowance", maxAllowance),
		selector(a.future, "indexFeed"):                   pack(a.future, "indexFeed", index),
		selector(a.future, "forwardFeed"):                 pack(a.future, "forwardFeed", forward),
		selector(a.engine, "getMarketFeeds"):              pack(a.engine, "getMarketFeeds", reference, forward, common.Address{}),
		selector(a.future, "markIndexBand"):               pack(a.future, "markIndexBand", big.NewInt(1e16)),
		selector(a.spot, "getSpot"):                       pack(a.spot, "getSpot", big.NewInt(1_100_000_000_000_000_000), big.NewInt(1e18)),
		selector(a.forward, "getForwardPrice"):            pack(a.forward, "getForwardPrice", big.NewInt(1_101_000_000_000_000_000), big.NewInt(1e18)),
	}
	var limitReads, limitEstimates, curveReads, otherWrites int
	phase := "fail"
	storedLimits := Limits{}
	var sentHash common.Hash
	var events []string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		var msg struct{ Input, Data string }
		if len(req.Params) > 0 {
			_ = json.Unmarshal(req.Params[0], &msg)
		}
		input := msg.Input + msg.Data
		var method string
		if len(input) >= 10 {
			method = input[:10]
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "eth_call":
			if method == selector(a.book, "limits") {
				limitReads++
				events = append(events, "limits")
				reply["result"] = pack(a.book, "limits", storedLimits)
				break
			}
			if method == selector(a.book, "curve") {
				curveReads++
				events = append(events, "curve")
				if phase == "succeed" {
					data := common.FromHex(input)
					args, err := a.book.Methods["curve"].Inputs.Unpack(data[4:])
					if err != nil {
						t.Error(err)
					}
					regions := []Region{{Lots: 30}}
					if args[1].(uint16) == 2 {
						regions = ParkCurveRegions()
					}
					reply["result"] = pack(a.book, "curve", regions)
					break
				}
			}
			if method == selector(a.book, "isRegistered") && phase == "succeed" {
				reply["result"] = pack(a.book, "isRegistered", true)
				break
			}
			if result, ok := answers[method]; ok {
				reply["result"] = result
			} else {
				reply["error"] = map[string]any{"code": -32000, "message": "unexpected eth_call " + method}
			}
		case "eth_estimateGas":
			if method == selector(a.book, "setLimits") {
				limitEstimates++
				events = append(events, "estimate limits")
				if phase == "succeed" {
					reply["result"] = "0x186a0"
					break
				}
			} else {
				otherWrites++
			}
			reply["error"] = map[string]any{"code": 3, "message": "execution reverted", "data": "0x"}
		case "eth_getTransactionCount":
			reply["result"] = "0x0"
		case "eth_maxPriorityFeePerGas":
			reply["result"] = "0x1"
		case "eth_getBlockByNumber":
			reply["result"] = &types.Header{Number: big.NewInt(1), Difficulty: big.NewInt(0), GasLimit: 30_000_000, BaseFee: big.NewInt(1)}
		case "eth_sendRawTransaction":
			var raw string
			_ = json.Unmarshal(req.Params[0], &raw)
			tx := new(types.Transaction)
			if err := tx.UnmarshalBinary(common.FromHex(raw)); err != nil {
				t.Error(err)
			}
			wantData, err := a.book.Pack("setLimits", big.NewInt(1), big.NewInt(58), uint32(100), uint32(100), true)
			if err != nil || !bytes.Equal(tx.Data(), wantData) {
				t.Errorf("signed transaction calldata %x, want setLimits %x (pack error %v)", tx.Data(), wantData, err)
			}
			sentHash = tx.Hash()
			storedLimits = Limits{100, 100, true}
			events = append(events, "send limits")
			reply["result"] = sentHash.Hex()
		case "eth_getTransactionReceipt":
			reply["result"] = &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: sentHash,
				BlockNumber: big.NewInt(1), Logs: []*types.Log{}}
		default:
			reply["error"] = map[string]any{"code": -32000, "message": "unexpected RPC " + req.Method}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	defer node.Close()
	eth, err := ethclient.Dial(node.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer eth.Close()
	c := &Chain{eth: eth, signer: signer, a: a, Book: book, SubAccounts: subAccounts,
		MarketID: big.NewInt(1), AccountID: big.NewInt(58), V2: true, V3: true,
		chainID: big.NewInt(8453), ReceiptTimeout: 5 * time.Second}
	p := params()
	p.MaxPositionLots, p.CurveLots, p.ParkCurve = 100, 30, 2
	_, _, err = Preflight(context.Background(), c, signer.Address(), p, 1, []Region{{Lots: 30}}, 2, false, discardLog())
	if err == nil || !strings.Contains(err.Error(), "set maker limits") {
		t.Fatalf("preflight should refuse an uninstalled limit: %v", err)
	}
	if limitReads != 2 || limitEstimates != 1 || curveReads != 0 || otherWrites != 0 {
		t.Fatalf("limit reads=%d estimates=%d, curve reads=%d other writes=%d", limitReads, limitEstimates, curveReads, otherWrites)
	}

	// A v2 book has no limits getter. With the same cap configuration it still keeps the park
	// curve path and advances to the ordinary curve check without a v3 read or write.
	c.V3 = false
	limitReads, limitEstimates, curveReads, otherWrites = 0, 0, 0, 0
	_, _, err = Preflight(context.Background(), c, signer.Address(), p, 1, []Region{{Lots: 30}}, 2, false, discardLog())
	if err == nil || !strings.Contains(err.Error(), "curve") || limitReads != 0 || limitEstimates != 0 || curveReads != 1 {
		t.Fatalf("v2: err=%v, limit reads=%d estimates=%d curve reads=%d", err, limitReads, limitEstimates, curveReads)
	}

	// Dry run on v3 reports the missing limit but does not send a transaction.
	c.V3 = true
	limitReads, limitEstimates, curveReads, otherWrites = 0, 0, 0, 0
	_, _, err = Preflight(context.Background(), c, signer.Address(), p, 1, []Region{{Lots: 30}}, 2, true, discardLog())
	if err == nil || !strings.Contains(err.Error(), "curve") || limitReads != 1 || limitEstimates != 0 || curveReads != 1 {
		t.Fatalf("dry run: err=%v, limit reads=%d estimates=%d curve reads=%d", err, limitReads, limitEstimates, curveReads)
	}

	// On a successful startup, the limit transaction and readback complete before even the
	// first curve lookup; the caller can start its update cycle only after Preflight returns.
	phase = "succeed"
	storedLimits = Limits{}
	limitReads, limitEstimates, curveReads, otherWrites = 0, 0, 0, 0
	events = nil
	_, _, err = Preflight(context.Background(), c, signer.Address(), p, 1, []Region{{Lots: 30}}, 2, false, discardLog())
	if err != nil {
		t.Fatalf("preflight with a successful local limit transaction: %v", err)
	}
	if storedLimits != (Limits{100, 100, true}) || limitReads != 3 || limitEstimates != 1 || curveReads != 2 || otherWrites != 0 {
		t.Fatalf("limits %+v, reads=%d estimates=%d curves=%d other writes=%d", storedLimits,
			limitReads, limitEstimates, curveReads, otherWrites)
	}
	if got, want := strings.Join(events, ","), "limits,limits,estimate limits,send limits,limits,curve,curve"; got != want {
		t.Fatalf("startup order %s, want %s", got, want)
	}

	// A restart with the same installed limits reaches quote setup without another transaction.
	limitReads, limitEstimates, curveReads, otherWrites = 0, 0, 0, 0
	events = nil
	_, _, err = Preflight(context.Background(), c, signer.Address(), p, 1, []Region{{Lots: 30}}, 2, false, discardLog())
	if err != nil || limitReads != 1 || limitEstimates != 0 || curveReads != 2 || otherWrites != 0 {
		t.Fatalf("matching limits restart: err=%v, reads=%d estimates=%d curves=%d other writes=%d", err,
			limitReads, limitEstimates, curveReads, otherWrites)
	}
}
