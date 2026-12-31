module github.com/anglesgirl/ech-proxy-android

go 1.26.0

// 必须 >= go1.26.5：修 CVE-2026-42505（crypto/tls ECH 隐私泄漏 ——
// 会泄漏 PSK 身份，使旁路观察者能去匿名化域名，等于 ECH 失效）。
// 客户端 ECH 的 API 自 go1.24 起未变（tls.Config.EncryptedClientHelloConfigList），
// 所以功能不依赖新版，纯为安全。
toolchain go1.26.8

require (
	github.com/refraction-networking/utls v1.8.2
	golang.org/x/net v0.65.0
)

require (
	github.com/andybalholm/brotli v1.0.6 // indirect
	github.com/klauspost/compress v1.17.4 // indirect
	golang.org/x/crypto v0.61.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)
