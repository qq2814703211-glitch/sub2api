package service

// PA05 接线：把个人接口密钥撤销器（UserPersonalAPIKeyService.Revoke）注入到
// 所有需要在安全事件后吊销 uak_ 的服务（AuthService 重置密码、UserService 改密、
// TotpService 关闭 2FA）。
//
// 为什么用返回哨兵类型而不是让调用方记得调 setter：
//   - AuthService/UserService/TotpService 都由 wire 直接构造，wire 不会自动调用 setter；
//   - 若把 Revoker 塞进各构造函数，会改动大量既有签名与测试夹具；
//   - 以哨兵类型作为依赖，wire 会在构建期强制实例化本 provider，从而保证注入完成。

// PersonalAPIKeyRevokeWiring 是已完成的接线哨兵的零值类型（不含状态）。
type PersonalAPIKeyRevokeWiring struct{}

// ProvidePersonalAPIKeyRevokeWiring 把 Revoker 注入到 Auth/User/Totp 三个服务。
// revoker 为 nil（例如未装配仓储）时安全空操作，不阻断启动。
func ProvidePersonalAPIKeyRevokeWiring(
	revoker *UserPersonalAPIKeyService,
	authService *AuthService,
	userService *UserService,
	totpService *TotpService,
) *PersonalAPIKeyRevokeWiring {
	if revoker != nil {
		if authService != nil {
			authService.SetPersonalAPIKeyRevoker(revoker)
		}
		if userService != nil {
			userService.SetPersonalAPIKeyRevoker(revoker)
		}
		if totpService != nil {
			totpService.SetPersonalAPIKeyRevoker(revoker)
		}
	}
	return &PersonalAPIKeyRevokeWiring{}
}
