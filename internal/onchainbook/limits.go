package onchainbook

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ethereum/go-ethereum/common"
)

// Limits is OnchainBook v3's cap in lots. An unset limit is unbounded, not reduce-only.
type Limits struct {
	MaxLongLots  uint32
	MaxShortLots uint32
	Set          bool
}

type makerLimitBook interface {
	MakerLimits(context.Context) (Limits, error)
	SetMakerLimits(context.Context, uint32, uint32) (common.Hash, error)
}

// ensureMakerLimits runs before preflight sets a curve or registers the maker, and before main
// starts the update cycle. An active, different limit is an operator decision, not ours to replace.
func ensureMakerLimits(ctx context.Context, book makerLimitBook, maxLots uint64, dryRun bool, log *slog.Logger) error {
	if maxLots > uint64(^uint32(0)) {
		return fmt.Errorf("MM_BOOK_MAX_POSITION_LOTS=%d exceeds the book's uint32 limit", maxLots)
	}
	want := Limits{MaxLongLots: uint32(maxLots), MaxShortLots: uint32(maxLots), Set: maxLots > 0}
	stored, err := book.MakerLimits(ctx)
	if err != nil {
		return fmt.Errorf("read maker limits: %w", err)
	}
	if stored == want {
		return nil
	}
	if stored.Set || stored.MaxLongLots != 0 || stored.MaxShortLots != 0 {
		return fmt.Errorf("on-chain maker limits are %+v, configured limits are %+v; refusing to overwrite an unexpected setting", stored, want)
	}
	if !want.Set {
		return nil
	}
	if dryRun {
		log.Warn("maker limits unset: would setLimits (dry run)", "long_lots", want.MaxLongLots, "short_lots", want.MaxShortLots)
		return nil
	}
	// A second read catches a change during preflight before this process signs a transaction.
	if latest, err := book.MakerLimits(ctx); err != nil {
		return fmt.Errorf("recheck maker limits: %w", err)
	} else if latest != stored {
		return fmt.Errorf("maker limits changed during preflight from %+v to %+v; refusing to overwrite", stored, latest)
	}
	hash, err := book.SetMakerLimits(ctx, want.MaxLongLots, want.MaxShortLots)
	if err != nil {
		return fmt.Errorf("set maker limits: %w", err)
	}
	installed, err := book.MakerLimits(ctx)
	if err != nil {
		return fmt.Errorf("read back maker limits after %s: %w", hash.Hex(), err)
	}
	if installed != want {
		return fmt.Errorf("maker limits after %s are %+v, want %+v", hash.Hex(), installed, want)
	}
	log.Info("maker limits set", "long_lots", want.MaxLongLots, "short_lots", want.MaxShortLots, "tx", hash.Hex())
	return nil
}
