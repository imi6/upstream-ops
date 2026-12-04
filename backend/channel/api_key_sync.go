package channel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/storage"
)

func reusableAPIKeyFingerprint(row storage.ChannelAPIKeySnapshot, channelType storage.ChannelType, hint string) bool {
	if row.FingerprintNormalization != APIKeyFingerprintNormalization(channelType) {
		return false
	}
	decoded, err := hex.DecodeString(row.Fingerprint)
	if err != nil || len(decoded) != 32 {
		return false
	}
	return hint == "" || hint == row.KeyHintHash
}

func reusableAPIKeySnapshot(row storage.ChannelAPIKeySnapshot, channelType storage.ChannelType, hash string, hint apiKeyMatchHint, hasExplicitMask bool) bool {
	if !hasExplicitMask {
		return reusableAPIKeyFingerprint(row, channelType, hash)
	}
	if hash == "" {
		return false
	}
	if reusableAPIKeyFingerprint(row, channelType, hash) {
		return true
	}
	// 兼容先前使用明文或空值作为提示的快照，要求已有前后缀与当前掩码均一致。
	return (row.KeyHintHash == "" || row.KeyHintHash == row.Fingerprint) &&
		sameAPIKeyMatchHint(row, hint) && reusableAPIKeyFingerprint(row, channelType, "")
}

func (s *APIKeyGroupSet) rememberSnapshotAPIKey(old storage.ChannelAPIKeySnapshot, binding apiKeyGroupBinding) {
	decoded, _ := hex.DecodeString(old.Fingerprint)
	var digest [32]byte
	copy(digest[:], decoded)
	s.rememberAPIKey(digest, binding)
	s.keyHints[binding.APIKeyID] = reuseAPIKeyMatchHint(old, s.keyHints[binding.APIKeyID])
}

// SyncAPIKeySnapshots 供后台任务和显式强制刷新统一采集密钥列表。
// 后台同步复用未变更密钥的持久化摘要，避免每轮都向上游读取完整 Key。
func (s *Service) SyncAPIKeySnapshots(ctx context.Context, channelID uint, force bool) error {
	if s.APIKeySnapshots == nil {
		return errors.New("密钥快照存储不可用")
	}
	unlock, err := s.lockAPIKeyGroups(ctx, channelID)
	if err != nil {
		return err
	}
	defer unlock()
	source, err := s.Channels.FindByID(channelID)
	if err != nil {
		return err
	}
	fail := func(syncErr error) error {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = s.APIKeySnapshots.MarkFailed(writeCtx, source, time.Now())
		return syncErr
	}
	previous, err := s.APIKeySnapshots.Load(ctx, channelID)
	if err != nil {
		return fail(err)
	}
	byID := make(map[int64]storage.ChannelAPIKeySnapshot, len(previous.Keys))
	for _, key := range previous.Keys {
		byID[key.APIKeyID] = key
	}

	// 同步始终重新获取密钥列表，避免分页缓存掩盖删除、迁组及新建密钥。
	s.apiKeyGroupSetCache.Delete(channelID)
	current, resolved, conn, session, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return fail(err)
	}
	if storage.APIKeySnapshotSource(current) != storage.APIKeySnapshotSource(source) {
		return fail(errors.New("渠道账号已变更，请重试密钥同步"))
	}
	set, err := s.fetchAPIKeyGroupSet(ctx, current, resolved, conn, session)
	if err != nil {
		return fail(err)
	}
	// 分组筛选仍可使用已有列表；快照不能丢掉无效或重复 ID 后宣称候选完整。
	if set.keyListInvalid {
		return fail(errors.New("密钥同步失败：上游返回无效或重复密钥 ID"))
	}
	// 仅在后台同步中复用渠道已配置的上游账户密码。
	var passwordRevealer connector.PasswordAPIKeyRevealer
	if !force && set.channelType == storage.ChannelTypeSub2API && resolved.Password != "" {
		passwordRevealer, _ = conn.(connector.PasswordAPIKeyRevealer)
	}
	passwordVerificationBlocked := false
	for _, candidate := range set.maskedKeys {
		id := candidate.binding.APIKeyID
		old, exists := byID[id]
		reusable := exists && reusableAPIKeySnapshot(old, set.channelType, set.keyHintHashes[id], set.keyHints[id], candidate.hasExplicitMask || candidate.passwordRevealAvailable)
		useExisting := !force
		if candidate.passwordRevealAvailable {
			useExisting = passwordRevealer == nil || !old.FingerprintStale
		}
		if reusable && useExisting {
			set.rememberSnapshotAPIKey(old, candidate.binding)
			if candidate.passwordRevealAvailable && old.FingerprintStale {
				set.unavailableAPIKey(id)
			}
			continue
		}

		var value string
		if ctx.Err() == nil {
			switch {
			case !candidate.passwordRevealAvailable:
				if key, revealErr := conn.RevealAPIKey(ctx, resolved, session, id); revealErr == nil {
					value = key
				}
			case passwordRevealer != nil:
				key, revealErr := passwordRevealer.RevealAPIKeyWithPassword(ctx, resolved, session, id, resolved.Password)
				if errors.Is(revealErr, connector.ErrAPIKeyPasswordVerificationBlocked) {
					passwordRevealer = nil
					passwordVerificationBlocked = true
				}
				if revealErr == nil && key != nil && key.ID == id {
					value = key.Key
				}
			}
		}
		full := normalizeFingerprintAPIKey(set.channelType, value)
		if full != "" && !maskedAPIKey(full) {
			set.keyHints[id] = newAPIKeyMatchHint(value)
			set.rememberAPIKey(sha256.Sum256([]byte(full)), candidate.binding)
			continue
		}
		set.unavailableAPIKey(id)
		// 读取失败但可比的密钥提示未变时，保留旧摘要并标记过期。
		if reusable {
			set.rememberSnapshotAPIKey(old, candidate.binding)
		}
	}
	byKeyID := make(map[int64]string, len(set.keyFingerprints))
	for digest, binding := range set.keyFingerprints {
		if binding.APIKeyID > 0 {
			byKeyID[binding.APIKeyID] = hex.EncodeToString(digest[:])
		}
	}
	at := time.Now()
	rows := make([]storage.ChannelAPIKeySnapshot, 0, len(set.bindings))
	complete := len(set.unavailableKeyIDs) == 0
	for id, binding := range set.bindings {
		_, unavailable := set.unavailableKeyIDs[id]
		fingerprint := byKeyID[id]
		if fingerprint == "" {
			unavailable = true
			complete = false
		}
		rows = append(rows, storage.ChannelAPIKeySnapshot{
			ChannelID: channelID, APIKeyID: id, GroupID: binding.GroupID, GroupName: binding.GroupName,
			Fingerprint: fingerprint, FingerprintNormalization: APIKeyFingerprintNormalization(set.channelType),
			KeyHintHash: set.keyHintHashes[id], FingerprintStale: unavailable, LastSeenAt: at,
			MaskedKey: set.keyHints[id].maskedKey, KeyPrefix: set.keyHints[id].prefix, KeySuffix: set.keyHints[id].suffix,
			KeyHintVersion: apiKeyHintVersion,
		})
	}
	summary := ""
	if !complete {
		summary = "部分密钥指纹暂不可用；可用旧指纹已保留"
		if passwordVerificationBlocked {
			summary += "。上游拒绝或限制密码验证，本轮已暂停后续密码验证"
		}
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.APIKeySnapshots.Replace(writeCtx, source, rows, complete, summary, at); err != nil {
		return fail(err)
	}
	return ctx.Err()
}

// persistAPIKeyMutation 复用管理操作已获得的结果，只更新本地快照，不追加上游请求。
func (s *Service) persistAPIKeyMutation(ctx context.Context, source *storage.Channel, key *connector.APIKey, deletedID int64) error {
	if s.APIKeySnapshots == nil {
		return errors.New("密钥快照存储不可用")
	}
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var row *storage.ChannelAPIKeySnapshot
	if key != nil && key.ID > 0 {
		row = &storage.ChannelAPIKeySnapshot{ChannelID: source.ID, APIKeyID: key.ID}
		state, err := s.APIKeySnapshots.Load(writeCtx, source.ID)
		if err == nil {
			for _, old := range state.Keys {
				if old.APIKeyID == key.ID {
					*row = old
					break
				}
			}
		}
		if key.GroupID != nil {
			row.GroupID = key.GroupID
		}
		group := strings.TrimSpace(key.Group)
		if source.Type == storage.ChannelTypeSub2API || group == "" {
			group = strings.TrimSpace(key.GroupName)
		}
		if group != "" {
			row.GroupName = group
		}
		value := normalizeFingerprintAPIKey(source.Type, key.Key)
		hasExplicitMask := strings.TrimSpace(key.KeyMasked) != ""
		if value != "" || hasExplicitMask {
			hint, matchHint := apiKeySnapshotHint(source.Type, *key)
			if value != "" && !maskedAPIKey(value) {
				fingerprint := apiKeyHintHash(source.Type, key.Key)
				matchHint = newAPIKeyMatchHint(key.Key)
				// 详情没有掩码时，保留先前已确认与该密钥相符的提示哈希。
				if source.Type == storage.ChannelTypeSub2API && !hasExplicitMask && row.KeyHintHash != "" &&
					(row.Fingerprint == fingerprint || sameAPIKeyMatchHint(*row, matchHint)) {
					hint = row.KeyHintHash
				}
				row.Fingerprint = fingerprint
				row.FingerprintStale = false
			} else if reusableAPIKeySnapshot(*row, source.Type, hint, matchHint, hasExplicitMask) {
				matchHint = reuseAPIKeyMatchHint(*row, matchHint)
			} else {
				row.Fingerprint = ""
				row.FingerprintStale = true
			}
			row.KeyHintHash = hint
			row.MaskedKey, row.KeyPrefix, row.KeySuffix = matchHint.maskedKey, matchHint.prefix, matchHint.suffix
			row.KeyHintVersion = apiKeyHintVersion
		}
		row.FingerprintNormalization = APIKeyFingerprintNormalization(source.Type)
		if (row.GroupID == nil || *row.GroupID <= 0) && row.GroupName == "" {
			row.FingerprintStale = true
		}
		row.LastSeenAt = time.Now()
	}
	if err := s.APIKeySnapshots.SaveMutation(writeCtx, source, row, deletedID); err != nil {
		_ = s.APIKeySnapshots.MarkFailed(writeCtx, source, time.Now())
		return err
	}
	return nil
}
