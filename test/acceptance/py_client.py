"""Python MCP SDK client driven over stdin/stdout with the same line protocol as ts_client.mjs.

First line: {"url", "token"}. Then {"tool", "arguments"} per call, answered with {"isError", "text", "ms"}
or {"error", "ms"}, or {"list": true}, answered with {"tools", "ms"}. EOF closes the session.
The token never reaches stdout.
"""

import json
import sys
import time

import anyio
import httpx2
from mcp import ClientSession, types
from mcp.client.streamable_http import streamable_http_client


def say(x) -> None:
    print(json.dumps(x), flush=True)


async def readline() -> str:
    return await anyio.to_thread.run_sync(sys.stdin.readline)


async def main() -> None:
    first = json.loads(await readline())
    try:
        async with (
            httpx2.AsyncClient(headers={"Authorization": f"Bearer {first['token']}"}, timeout=30) as http,
            streamable_http_client(first["url"], http_client=http) as (read, write),
            ClientSession(read, write) as session,
        ):
            await session.initialize()
            say({"connected": True})
            while line := await readline():
                msg = json.loads(line)
                start = time.perf_counter()
                ms = lambda: round((time.perf_counter() - start) * 1000, 3)
                try:
                    if msg.get("list"):
                        tools, cursor = [], None
                        while True:
                            res = await session.list_tools(params=types.PaginatedRequestParams(cursor=cursor) if cursor else None)
                            tools += [t.model_dump(mode="json", by_alias=True, exclude_none=True) for t in res.tools]
                            if not (cursor := res.next_cursor):
                                break
                        say({"tools": tools, "ms": ms()})
                    else:
                        with anyio.fail_after(30):
                            res = await session.call_tool(msg["tool"], msg.get("arguments"))
                        say({"isError": bool(res.is_error), "text": res.content[0].text, "ms": ms()})
                except Exception as err:  # reported to the driver, never fatal
                    say({"error": repr(err)[:300], "ms": ms()})
    except Exception as err:
        say({"error": repr(err)[:300]})


if __name__ == "__main__":
    anyio.run(main)
