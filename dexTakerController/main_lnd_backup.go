package main

import (
	"context"
	"log"
	"strings"
	"time"

	"dexTakerController/internal/db"
	lnd "dexTakerController/internal/wallethub"
)

func mergeLNDInitConfig(fileCfg lnd.InitConfig, mnemonic string) lnd.InitConfig {
	cfg := fileCfg
	mnemonic = strings.TrimSpace(mnemonic)
	if mnemonic != "" {
		cfg.CipherSeedMnemonic = strings.Fields(mnemonic)
	}
	return cfg
}

func importLNDSeedFromFile(ctx context.Context, repo *db.TransactionRepository, accountID int64, fileCfg lnd.InitConfig) error {
	if len(fileCfg.CipherSeedMnemonic) == 0 {
		return nil
	}
	return repo.EnsureLNDSeed(ctx, accountID, strings.Join(fileCfg.CipherSeedMnemonic, " "))
}

type lndChannelBackupRepository interface {
	LatestLNDChannelBackup(ctx context.Context, accountID int64) (*db.LNDChannelBackup, error)
	RecordLNDChannelBackup(ctx context.Context, accountID int64, channelCount int, multiChanBackup []byte) error
}

type lndChannelBackupVerifier interface {
	VerifyChannelBackups(ctx context.Context, multiChanBackup []byte) error
}

func loadLNDChannelBackupRestore(ctx context.Context, repo lndChannelBackupRepository, accountID int64) []byte {
	raw, _ := loadLNDChannelBackupRestoreInfo(ctx, repo, accountID)
	return raw
}

func loadLNDChannelBackupRestoreInfo(ctx context.Context, repo lndChannelBackupRepository, accountID int64) ([]byte, int) {
	backup, err := repo.LatestLNDChannelBackup(ctx, accountID)
	if err != nil {
		log.Printf("warning: failed to load LND channel backup from database: %v", err)
		return nil, 0
	}
	if backup == nil || len(backup.MultiChanBackup) == 0 {
		return nil, 0
	}
	return backup.MultiChanBackup, backup.ChannelCount
}

func persistLNDChannelBackup(ctx context.Context, repo lndChannelBackupRepository, client *lnd.Client, accountID int64) error {
	if client == nil {
		return nil
	}
	raw, channelCount := client.LastExportedChannelBackup()
	return persistLNDChannelBackupPayload(ctx, repo, client, accountID, raw, channelCount)
}

func persistLNDChannelBackupPayload(
	ctx context.Context,
	repo lndChannelBackupRepository,
	verifier lndChannelBackupVerifier,
	accountID int64,
	raw []byte,
	channelCount int,
) error {
	if len(raw) == 0 {
		log.Println("LND channel backup export returned no multi-channel backup payload")
		return nil
	}
	latest, latestErr := repo.LatestLNDChannelBackup(ctx, accountID)
	if latestErr != nil {
		log.Printf("warning: could not read latest LND channel backup before persist: %v", latestErr)
	}
	// Never overwrite a non-empty channel backup with a 0-channel stub (for
	// example if LND restarted before channel restore completed).
	if channelCount == 0 && latest != nil && latest.ChannelCount > 0 {
		log.Printf("warning: preserving existing %d-channel LND backup in database; refusing to overwrite with 0-channel payload", latest.ChannelCount)
		return nil
	}
	// Deduplicate unchanged backups so periodic exports do not grow the table
	// unboundedly every backup interval (LND re-encrypts with a fresh random
	// nonce on every export, so verify via LND instead of comparing bytes).
	if latest != nil && latest.ChannelCount == channelCount {
		if channelCount == 0 {
			return nil
		}
		if verifier != nil && len(latest.MultiChanBackup) > 0 {
			if err := verifier.VerifyChannelBackups(ctx, latest.MultiChanBackup); err == nil {
				return nil
			}
		}
	}
	if err := repo.RecordLNDChannelBackup(ctx, accountID, channelCount, raw); err != nil {
		return err
	}
	log.Printf("LND channel backup stored (%d channel(s), %d bytes)", channelCount, len(raw))
	return nil
}

func runLNDChannelBackupSubscription(ctx context.Context, repo lndChannelBackupRepository, client *lnd.Client, accountID int64) {
	if client == nil {
		return
	}
	backoff := 5 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := client.SubscribeChannelBackups(ctx, func(raw []byte, channelCount int) {
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if saveErr := persistLNDChannelBackupPayload(saveCtx, repo, client, accountID, raw, channelCount); saveErr != nil {
				log.Printf("warning: event-driven LND channel backup persist failed: %v", saveErr)
			}
		})
		if ctx.Err() != nil {
			return
		}
		log.Printf("warning: LND channel backup subscription ended (%v); reconnecting in %s", err, backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func runPeriodicLNDChannelBackup(ctx context.Context, interval time.Duration, repo lndChannelBackupRepository, client *lnd.Client, accountID int64) {
	if client == nil || interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := client.ExportChannelBackup(ctx); err != nil {
				log.Printf("warning: periodic LND channel backup export failed: %v", err)
				continue
			}
			if err := persistLNDChannelBackup(ctx, repo, client, accountID); err != nil {
				log.Printf("warning: periodic LND channel backup failed: %v", err)
			}
		}
	}
}

func parseLNDBackupInterval(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	interval, err := time.ParseDuration(raw)
	if err != nil || interval <= 0 {
		return fallback
	}
	return interval
}
