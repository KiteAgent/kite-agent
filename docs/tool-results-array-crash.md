# toolResults 形状导致的整块崩溃

> 日期：2026-12-31。用户提供了 App 的诊断包，里面有决定性证据。

## 症状

App 里整个会话块变成一张错误卡片：

```
这一块没画出来
iterator method is not callable
只影响这一块，其他页面照常可用。
```

## 诊断包里的关键现场

```
[last crash]
at: 2026-12-31T08:30:53.453Z
kind: region
message: iterator method is not callable
  at applyToolResultPatches (main.jsbundle:139403:5)
  at anonymous (main.jsbundle:505910:76)
  at basicStateReducer (main.jsbundle:8833:49)
  at ChatSessionRuntime (main.jsbundle:493810:3)
```

`applyToolResultPatches` 对 `toolResults` 做了迭代，但拿到的不是可迭代对象。

## 根因：`toolResults` 应该是**数组**，我们给的是**对象**

### DSH 的真实形状（probe 取基准）

```json
{
  "ok": true,
  "items": [ … ],
  "lastSeq": 4,
  "oldestSeq": 1,
  "toolResults": [
    {"callId": "call_60daf34ec48d49259d99ffbcdf8fbf76", "state": "ok"},
    {"callId": "call_c1e526ec7e0a4e8fa722b9de6dc75b8e", "state": "ok"},
    {"callId": "call_2f42dc17b6244f29b4448cad80d02920", "state": "ok"}
  ]
}
```

**类型是 `list`，长度 37。**

### 我们的形状（错的）

```json
{"toolResults": {"call_7cd3…": {"isError": false, "output": "…", "seq": 3}}}
```

对象没有 `Symbol.iterator`，`[...obj]` 直接抛 `iterator method is not callable`。

## DSH 的生成逻辑（`toolResultPatchesFor`）

```js
return [...buildToolResultMap(events).entries()].map(([callId, result]) => {
  const state = toolStepState(result);
  if (!bodies || delivered.has(callId)) return { callId, state };
  return {
    callId,
    state,
    ...(result.output ? { output: result.output } : {}),
    ...(result.images?.length ? { images: result.images } : {}),
  };
});
```

两个要点：

1. **数组**，每项 `{callId, state, output?, images?}`
2. **省字节口径**：已经随 `items[].blocks` 下发过 `tool-call` 块的 callId，
   只回 `{callId, state}`，不带 `output`（正文已经给了）

## 修复后

```json
"toolResults": [
  {"callId": "call_7cd3ffdee5bc4764b213527c94a5c8ec", "seq": 3, "state": "ok"}
]
```

- 类型：`list` ✅
- `turnProcess.steps[].resultSeq` 仍正确（`seq` 跟着 patch 一起给）✅
- 已下发过的 callId 不带 `output`（省字节）✅

## 顺带修的高频 404

诊断包里这些端点**每分钟打一次、每次 404**，会让 App 刷错误提示：

| 端点 | 原来 | 现在 |
|---|---|---|
| `GET /schedule/list` | 404 | `{"ok":true,"records":[],"serverNow":…}` |
| `GET /host-notice` | 404 | `{"ok":true,"notice":null}` |
| `GET /skills` | 404 | `{"ok":true,"skills":[]}` |
| `GET /extension/cards` | 404 | `{"ok":true,"cards":[]}` |
| `GET /plugin/self` | 404 | `{"ok":true,"plugin":{…}}` |
| `GET /host-settings` | 404 | `{"ok":true,"revision":1,"settings":{}}` |

**为什么回空集合而不是 404**：`404` 会让 App 判定「宿主没这个能力」并反复重试/报错；
回 `200 + 空集合` 是 DSH 自己的空状态口径（`host-notice` 的源码注释原话：
「当成『没有提示』，App 不画，也不把这当成一次故障」）。
