module github.com/KotlinHero/intranet-agent

// 硬约束：这是最后能跑在 Windows 7 上的 Go 版本。
// Go 1.21+ 的运行时依赖 Windows 8+ 的 API（bcryptprimitives!ProcessPrng），
// 在 Win7 上会直接起不来。**不要为了用新语法/新标准库而提升这一行。**
// 因此本项目也不能用 log/slog(1.21+)、slices/maps(1.21+)、min/max 内建(1.21+)。
go 1.20

require golang.org/x/sys v0.15.0

require golang.org/x/crypto v0.17.0
