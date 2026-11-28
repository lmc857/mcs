# sipgo 上游补丁

本仓库在 `third_party/sipgo` 维护 sipgo v1.7.3 的本地 fork，并在主 `go.mod` 中：

```text
replace github.com/emiago/sipgo => ./third_party/sipgo
```

## sipgo-cancel-200-totag.patch

修复 sipgo v1.7.3 在匹配到 INVITE 事务时，CANCEL 的 200 OK 使用新生成的
To-tag（而不是已被 INVITE 事务使用的 UAS tag），违反 RFC 3261 §8.2.6.2。
MCS 侧的 487 To-tag 由 `copyInviteToTag` 修复，本补丁只覆盖 CANCEL 的 200 OK。

## sipgo-cancel-nil-response.patch

修复 `DialogClientSession.inviteCancel` 在 CANCEL 事务返回空 response 时对
`res.StatusCode` 解引用导致的 panic；改为返回明确错误。

## 维护说明

- 两个补丁均已应用到 `third_party/sipgo`。
- sipgo 上游发版包含修复后，建议删除本地 fork、移除 `replace`，恢复官方模块。
