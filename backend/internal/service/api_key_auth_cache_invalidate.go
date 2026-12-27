package service

import "context"

// InvalidateAuthCacheByKey 清除指定 API Key 的认证缓存
func (s *APIKeyService) InvalidateAuthCacheByKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	cacheKey := s.authCacheKey(key)
	s.deleteAuthCache(ctx, cacheKey)
}

// InvalidateAuthCacheByUserID 清除用户相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByUserID(ctx context.Context, userID int64) {
	if userID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByUserID(ctx, userID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

// InvalidateAuthCacheByGroupID 清除分组相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByGroupID(ctx context.Context, groupID int64) {
	if groupID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByGroupID(ctx, groupID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

func (s *APIKeyService) deleteAuthCacheByKeys(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		s.deleteAuthCache(ctx, s.authCacheKey(key))
	}
}

// InvalidateAuthCacheByTeamID 清除某团队下全部 API Key 的认证缓存（gc320 B1/B2）。
// 团队状态、团队日/月预算、团队余额变化后，该团队的每个 Key 的准入结论都可能改变，
// 因此必须整团驱逐，否则已预热的认证快照会把「团队已停用/预算已耗尽」挡住看不见。
func (s *APIKeyService) InvalidateAuthCacheByTeamID(ctx context.Context, teamID int64) {
	if s == nil || teamID <= 0 {
		return
	}
	keys, err := s.listTeamAPIKeySecrets(ctx, teamID, 0)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

// InvalidateAuthCacheByTeamAndUserID 清除某成员在某团队下创建的 API Key 认证缓存。
// 成员停用/移除/配额重置只影响该成员自己的 Key，按 (team,user) 精确驱逐，
// 不动同团队其他成员的缓存（与参考 api_key_auth_cache_invalidate.go:203 同口径）。
func (s *APIKeyService) InvalidateAuthCacheByTeamAndUserID(ctx context.Context, teamID, userID int64) {
	if s == nil || teamID <= 0 || userID <= 0 {
		return
	}
	keys, err := s.listTeamAPIKeySecrets(ctx, teamID, userID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

// listTeamAPIKeySecrets 列出团队（可限定创建者）下所有未软删 Key 的明文，
// 用于按 sha256 计算认证缓存键。userID<=0 表示不限创建者。
// 本机 api_keys 无 key_hash 列，认证缓存键统一由 api_keys.key 现算 SHA-256，
// 与 938 的 enqueue_team_auth_cache_invalidation 同口径。
func (s *APIKeyService) listTeamAPIKeySecrets(ctx context.Context, teamID, userID int64) ([]string, error) {
	lister, ok := s.apiKeyRepo.(teamAPIKeySecretLister)
	if !ok {
		return nil, nil
	}
	return lister.ListTeamAPIKeySecrets(ctx, teamID, userID)
}

// teamAPIKeySecretLister 由 repository 侧实现；抽成可选接口，
// 避免给 APIKeyRepository 主接口加方法而波及全部测试桩。
type teamAPIKeySecretLister interface {
	ListTeamAPIKeySecrets(ctx context.Context, teamID, userID int64) ([]string, error)
}
