package service

import "context"

// TrafficKeyOption 是用户流量页「按 API Key 筛选」下拉的一行。
//
// 只含 id/name/deleted：不含 sk- 明文，也不含 key_hash。
// Deleted=true 表示该 Key 已被软删——用户删掉 Key 后仍要能按它筛选历史流量
// （参考 repository/user_traffic.go:85-120 的「Deletion does not revoke the
// owner's ability to inspect their historical traffic.」）。
type TrafficKeyOption struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Deleted bool   `json:"deleted"`
}

// UserTrafficKeyOptionReader 是流量页 Key 下拉的数据源端口。
// userID 一律由调用方从认证主体取，本接口不接受他人 id。
type UserTrafficKeyOptionReader interface {
	TrafficKeyOptions(ctx context.Context, userID int64, query string) ([]TrafficKeyOption, error)
}
