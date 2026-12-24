// Package version 保存构建版本信息（由 CI 的 -ldflags 注入）。
package version

// Version 是构建时注入的版本号（git describe 或语义版本），开发构建为 dev。
var Version = "dev"

// Commit 是构建时的提交哈希（可空）。
var Commit = ""
