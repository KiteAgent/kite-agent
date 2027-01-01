#!/usr/bin/env python3
"""MCP stdio 插件示例 —— 验证"不重新编译主二进制就能增加工具"。

协议：JSON-RPC 2.0 over stdin/stdout，换行分隔。
实现最小子集：initialize / notifications/initialized / tools/list / tools/call

用法（写进 data/config.json 的 plugins 数组）：

```json
{
  "plugins": [
    {
      "name": "demo",
      "command": "python3",
      "args": ["tests/plugins/mcp-demo.py"],
      "risk": "read"
    }
  ]
}
```

加载后 agent 会多出两个工具：`demo.roll_dice`、`demo.echo`。
主二进制**不需要重新编译**。
"""
import json
import random
import sys

TOOLS = [
    {
        "name": "roll_dice",
        "description": "掷骰子。可指定面数（默认 6）与次数（默认 1）。",
        "inputSchema": {
            "type": "object",
            "properties": {
                "sides": {"type": "integer", "description": "面数，默认 6"},
                "count": {"type": "integer", "description": "次数，默认 1"},
            },
        },
    },
    {
        "name": "echo",
        "description": "原样返回传入的文本，用于验证插件链路是否通。",
        "inputSchema": {
            "type": "object",
            "properties": {"text": {"type": "string", "description": "要回显的文本"}},
            "required": ["text"],
        },
    },
]


def respond(msg_id, result=None, error=None):
    out = {"jsonrpc": "2.0", "id": msg_id}
    if error is not None:
        out["error"] = error
    else:
        out["result"] = result
    sys.stdout.write(json.dumps(out, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def main():
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        try:
            req = json.loads(line)
        except json.JSONDecodeError:
            continue

        method = req.get("method")
        msg_id = req.get("id")

        # 通知（没有 id）不需要回包
        if msg_id is None:
            continue

        if method == "initialize":
            respond(msg_id, {
                "protocolVersion": "2024-11-05",
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "kite-demo-plugin", "version": "0.1.0"},
            })
        elif method == "tools/list":
            respond(msg_id, {"tools": TOOLS})
        elif method == "tools/call":
            params = req.get("params") or {}
            name = params.get("name")
            args = params.get("arguments") or {}

            if name == "roll_dice":
                sides = int(args.get("sides", 6))
                count = int(args.get("count", 1))
                if sides < 2:
                    respond(msg_id, error={"code": -32602, "message": "面数至少为 2"})
                    continue
                rolls = [random.randint(1, sides) for _ in range(max(1, count))]
                text = f"掷 {count}d{sides}：{' + '.join(str(r) for r in rolls)} = {sum(rolls)}"
                respond(msg_id, {"content": [{"type": "text", "text": text}]})
            elif name == "echo":
                text = str(args.get("text", ""))
                respond(msg_id, {"content": [{"type": "text", "text": text}]})
            else:
                respond(msg_id, error={"code": -32602, "message": f"未知工具 {name}"})
        else:
            respond(msg_id, error={"code": -32601, "message": f"未知方法 {method}"})


if __name__ == "__main__":
    main()
