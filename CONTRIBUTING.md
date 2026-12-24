# 贡献指南

感谢关注 sysos_backup！欢迎以 issue、bug 报告、文档改进和代码贡献等各种形式参与。

## 提交 issue

- 报告 bug 时请附上：sysos_backup 版本（`git describe` 或 commit）、操作系统、
  复现步骤、完整报错输出。涉及数据问题时请附 `sysos_backup verify` 的结果
  （注意脱敏，不要粘贴敏感路径或数据内容）。
- 功能建议请先描述使用场景，便于评估设计。

## 开发流程

```bash
git clone <本仓库>
cd sysos_backup
go test ./...          # 全部测试应通过
go vet ./...
gofmt -l .             # 应无输出
```

提交前请确保：

1. `go test ./...` 全绿；涉及并发代码的建议在本机跑一次 `go test -race ./...`。
2. 新功能或修 bug 附带对应的测试用例。
3. 代码遵循 `gofmt` 格式；注释与标识符风格与现有代码一致（本仓库注释以中文为主）。
4. commit message 用一句清晰的中文或英文说明动机，而不仅仅是"fix"。

## 设计变更

存储格式（块文件布局、指纹算法、快照元数据结构）一经发布就需要长期兼容，
任何涉及 `docs/design.md` 所述格式的改动请先开 issue 讨论。

## 行为准则

请保持友善与尊重，详见仓库根目录的行为准则（如有）。
