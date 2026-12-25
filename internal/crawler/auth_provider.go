package crawler

// AuthProvider 为 HTTP 客户端提供动态 SSO 认证凭据接口（由 internal/auth 实现）
type AuthProvider interface {
	GetSSOUUID() string
	GetSSOCookie() string
}
