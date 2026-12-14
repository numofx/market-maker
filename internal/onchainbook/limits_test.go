package onchainbook

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
)

type fakeMakerLimitBook struct {
	stored     Limits
	reads      int
	writes     int
	events     []string
	onRead     func(int) (Limits, error)
	writeError error
	noPersist  bool
}

func (f *fakeMakerLimitBook) MakerLimits(context.Context) (Limits, error) {
	f.reads++
	f.events = append(f.events, "read")
	if f.onRead != nil {
		return f.onRead(f.reads)
	}
	return f.stored, nil
}

func (f *fakeMakerLimitBook) SetMakerLimits(_ context.Context, long, short uint32) (common.Hash, error) {
	f.writes++
	f.events = append(f.events, "set")
	if f.writeError != nil {
		return common.Hash{}, f.writeError
	}
	if !f.noPersist {
		f.stored = Limits{MaxLongLots: long, MaxShortLots: short, Set: true}
	}
	return common.Hash{1}, nil
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestUnsetMakerLimitsAreInstalledBeforeSetupContinues(t *testing.T) {
	book := &fakeMakerLimitBook{}
	if err := ensureMakerLimits(context.Background(), book, 5000, false, discardLog()); err != nil {
		t.Fatal(err)
	}
	if want := (Limits{5000, 5000, true}); book.stored != want {
		t.Fatalf("installed %+v, want %+v", book.stored, want)
	}
	if want := []string{"read", "read", "set", "read"}; !reflect.DeepEqual(book.events, want) {
		t.Fatalf("setup continued before limit was read back: %v, want %v", book.events, want)
	}
}

func TestMatchingMakerLimitsNeedNoWrite(t *testing.T) {
	book := &fakeMakerLimitBook{stored: Limits{5000, 5000, true}}
	if err := ensureMakerLimits(context.Background(), book, 5000, false, discardLog()); err != nil || book.reads != 1 || book.writes != 0 {
		t.Fatalf("matching limits: reads=%d writes=%d err=%v", book.reads, book.writes, err)
	}
}

func TestDryRunReportsUnsetMakerLimitsWithoutWriting(t *testing.T) {
	book := &fakeMakerLimitBook{}
	var output strings.Builder
	log := slog.New(slog.NewTextHandler(&output, nil))
	if err := ensureMakerLimits(context.Background(), book, 5000, true, log); err != nil || book.writes != 0 || book.reads != 1 {
		t.Fatalf("dry run: reads=%d writes=%d err=%v", book.reads, book.writes, err)
	}
	if !strings.Contains(output.String(), "would setLimits") {
		t.Fatalf("dry run did not report the pending limit: %s", output.String())
	}
}

func TestNoConfiguredCapLeavesAnUnsetBookAlone(t *testing.T) {
	book := &fakeMakerLimitBook{}
	if err := ensureMakerLimits(context.Background(), book, 0, false, discardLog()); err != nil || book.writes != 0 {
		t.Fatalf("no cap: writes=%d err=%v", book.writes, err)
	}
}

func TestUnexpectedMakerLimitsRefuseToOverwrite(t *testing.T) {
	for _, stored := range []Limits{{4000, 5000, true}, {5000, 5000, true}, {4000, 4000, false}} {
		max := uint64(5000)
		if stored == (Limits{5000, 5000, true}) {
			max = 0
		}
		book := &fakeMakerLimitBook{stored: stored}
		if err := ensureMakerLimits(context.Background(), book, max, false, discardLog()); err == nil || book.writes != 0 {
			t.Fatalf("stored %+v configured %d: writes=%d err=%v", stored, max, book.writes, err)
		}
	}
}

func TestChangingOrUnreadableMakerLimitsBlockTheWrite(t *testing.T) {
	book := &fakeMakerLimitBook{onRead: func(n int) (Limits, error) {
		if n == 2 {
			return Limits{3000, 3000, true}, nil
		}
		return Limits{}, nil
	}}
	if err := ensureMakerLimits(context.Background(), book, 5000, false, discardLog()); err == nil || book.writes != 0 {
		t.Fatalf("changed before send: writes=%d err=%v", book.writes, err)
	}
	book = &fakeMakerLimitBook{onRead: func(int) (Limits, error) { return Limits{}, errors.New("rpc down") }}
	if err := ensureMakerLimits(context.Background(), book, 5000, false, discardLog()); err == nil || book.writes != 0 {
		t.Fatalf("unavailable read: writes=%d err=%v", book.writes, err)
	}
}

func TestMakerLimitWriteMustBeConfirmed(t *testing.T) {
	book := &fakeMakerLimitBook{noPersist: true}
	if err := ensureMakerLimits(context.Background(), book, 5000, false, discardLog()); err == nil || book.writes != 1 {
		t.Fatalf("missing readback: writes=%d err=%v", book.writes, err)
	}
}

func TestMakerCapMustFitTheContract(t *testing.T) {
	book := &fakeMakerLimitBook{}
	if err := ensureMakerLimits(context.Background(), book, uint64(^uint32(0))+1, false, discardLog()); err == nil || book.reads != 0 {
		t.Fatalf("uint32 overflow: reads=%d err=%v", book.reads, err)
	}
}

func TestMakerLimitCalldataMatchesCast(t *testing.T) {
	a, err := loadABIs()
	if err != nil {
		t.Fatal(err)
	}
	c := &Chain{a: a, MarketID: big.NewInt(1), AccountID: big.NewInt(58), V3: true}
	data, err := c.SetMakerLimitsCalldata(5000, 5000)
	if err != nil {
		t.Fatal(err)
	}
	const want = "84def0d3" +
		"0000000000000000000000000000000000000000000000000000000000000001" +
		"000000000000000000000000000000000000000000000000000000000000003a" +
		"0000000000000000000000000000000000000000000000000000000000001388" +
		"0000000000000000000000000000000000000000000000000000000000001388" +
		"0000000000000000000000000000000000000000000000000000000000000001"
	if got := hex.EncodeToString(data); got != want {
		t.Fatalf("calldata %s, cast says %s", got, want)
	}
	c.V3 = false
	if _, err := c.SetMakerLimitsCalldata(5000, 5000); err == nil {
		t.Fatal("older book accepted v3 setLimits calldata")
	}
}

func TestMakerLimitsDecodesTheV3Tuple(t *testing.T) {
	a, err := loadABIs()
	if err != nil {
		t.Fatal(err)
	}
	want := Limits{MaxLongLots: 5000, MaxShortLots: 10000, Set: true}
	encoded, err := a.book.Methods["limits"].Outputs.Pack(want)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct{ ID json.RawMessage }
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": hexutil.Encode(encoded)})
	}))
	defer srv.Close()
	eth, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer eth.Close()
	c := &Chain{eth: eth, a: a, MarketID: big.NewInt(1), AccountID: big.NewInt(58), V3: true}
	got, err := c.MakerLimits(context.Background())
	if err != nil || got != want || calls != 1 {
		t.Fatalf("limits %+v err=%v calls=%d; want %+v", got, err, calls, want)
	}
	c.V3 = false
	if _, err := c.MakerLimits(context.Background()); err == nil || calls != 1 {
		t.Fatalf("older book read a v3 limit: err=%v calls=%d", err, calls)
	}
}

func TestDetectV3(t *testing.T) {
	a, err := loadABIs()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := a.book.Methods["limits"].Outputs.Pack(Limits{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		result string
		rpcErr map[string]any
		v3     bool
		fail   bool
	}{
		{name: "v3", result: hexutil.Encode(encoded), v3: true},
		{name: "v2 bare revert", rpcErr: map[string]any{"code": 3, "message": "execution reverted", "data": "0x"}},
		{name: "v2 bare revert without data", rpcErr: map[string]any{"code": -32000, "message": "execution reverted"}},
		{name: "rate limited", rpcErr: map[string]any{"code": 429, "message": "too many requests"}, fail: true},
		{name: "custom revert", rpcErr: map[string]any{"code": 3, "message": "execution reverted", "data": "0x7d258704"}, fail: true},
		{name: "short response", result: "0x", fail: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ ID json.RawMessage }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
				}
				reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
				if tc.rpcErr != nil {
					reply["error"] = tc.rpcErr
				} else {
					reply["result"] = tc.result
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer srv.Close()
			eth, err := ethclient.Dial(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			defer eth.Close()
			c := &Chain{eth: eth, a: a, MarketID: big.NewInt(1), AccountID: big.NewInt(58)}
			got, err := c.detectV3(context.Background())
			if got != tc.v3 || (err != nil) != tc.fail {
				t.Fatalf("v3=%v err=%v, want v3=%v fail=%v", got, err, tc.v3, tc.fail)
			}
		})
	}
}
