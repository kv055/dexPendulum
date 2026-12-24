package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"dexTakerController/internal/db"
	lnd "dexTakerController/internal/wallethub"
)

func TestMergeLNDInitConfigPrefersDatabaseMnemonic(t *testing.T) {
	fileCfg := lnd.InitConfig{}
	merged := mergeLNDInitConfig(fileCfg, "one two three four five six seven eight nine ten eleven twelve thirteen fourteen fifteen sixteen seventeen eighteen nineteen twenty twentyone twentytwo twentythree twentyfour")
	if len(merged.CipherSeedMnemonic) != 24 {
		t.Fatalf("mnemonic words = %d, want 24", len(merged.CipherSeedMnemonic))
	}
}

func TestParseLNDBackupInterval(t *testing.T) {
	fallback := 10 * time.Minute
	if got := parseLNDBackupInterval("15m", fallback); got != 15*time.Minute {
		t.Fatalf("interval = %v, want 15m", got)
	}
	if got := parseLNDBackupInterval("invalid", fallback); got != fallback {
		t.Fatalf("invalid interval fallback = %v, want %v", got, fallback)
	}
}

type fakeLNDChannelBackupRepo struct {
	latest      *db.LNDChannelBackup
	stored      []byte
	storedCount int
	recordCalls int
}

func (f *fakeLNDChannelBackupRepo) LatestLNDChannelBackup(context.Context, int64) (*db.LNDChannelBackup, error) {
	return f.latest, nil
}

func (f *fakeLNDChannelBackupRepo) RecordLNDChannelBackup(_ context.Context, _ int64, channelCount int, multiChanBackup []byte) error {
	f.recordCalls++
	f.storedCount = channelCount
	f.stored = append([]byte(nil), multiChanBackup...)
	return nil
}

type fakeSCBVerifier struct {
	err error
}

func (f fakeSCBVerifier) VerifyChannelBackups(context.Context, []byte) error {
	return f.err
}

func TestLoadLNDChannelBackupRestore(t *testing.T) {
	repo := &fakeLNDChannelBackupRepo{
		latest: &db.LNDChannelBackup{
			MultiChanBackup: []byte("stored-scb"),
			ChannelCount:    2,
		},
	}
	got, count := loadLNDChannelBackupRestoreInfo(context.Background(), repo, 1)
	if string(got) != "stored-scb" || count != 2 {
		t.Fatalf("restore = (%q, %d), want (stored-scb, 2)", got, count)
	}
}

func TestPersistLNDChannelBackupRefusesZeroChannelClobber(t *testing.T) {
	repo := &fakeLNDChannelBackupRepo{
		latest: &db.LNDChannelBackup{
			MultiChanBackup: []byte("real-two-channel-scb"),
			ChannelCount:    2,
		},
	}
	if err := persistLNDChannelBackupPayload(context.Background(), repo, fakeSCBVerifier{}, 1, []byte("empty-header"), 0); err != nil {
		t.Fatalf("persistLNDChannelBackupPayload: %v", err)
	}
	if repo.recordCalls != 0 {
		t.Fatalf("recordCalls = %d, want 0 (must not overwrite 2-channel backup with 0-channel stub)", repo.recordCalls)
	}
}

func TestPersistLNDChannelBackupDeduplicatesVerifiedSnapshot(t *testing.T) {
	repo := &fakeLNDChannelBackupRepo{
		latest: &db.LNDChannelBackup{
			MultiChanBackup: []byte("previous-nonce-scb"),
			ChannelCount:    2,
		},
	}
	// Same channel count and existing DB snapshot still verifies -> skip redundant insert.
	if err := persistLNDChannelBackupPayload(context.Background(), repo, fakeSCBVerifier{err: nil}, 1, []byte("new-nonce-scb"), 2); err != nil {
		t.Fatalf("persistLNDChannelBackupPayload (unchanged): %v", err)
	}
	if repo.recordCalls != 0 {
		t.Fatalf("recordCalls = %d, want 0 when latest backup still verifies", repo.recordCalls)
	}

	// Channel set changed (same count, but old snapshot no longer verifies) -> persist fresh row.
	if err := persistLNDChannelBackupPayload(context.Background(), repo, fakeSCBVerifier{err: errors.New("channel mismatch")}, 1, []byte("updated-set-scb"), 2); err != nil {
		t.Fatalf("persistLNDChannelBackupPayload (changed): %v", err)
	}
	if repo.recordCalls != 1 || string(repo.stored) != "updated-set-scb" || repo.storedCount != 2 {
		t.Fatalf("after change: calls=%d stored=%q count=%d", repo.recordCalls, repo.stored, repo.storedCount)
	}
}
