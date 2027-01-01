# Where the tools come from

Descriptions and property descriptions in `tools.json` were extracted by script from the source text below (nothing was executed). Fetched 2027-01-01.

| server id | repo | file(s) | commit | licence |
|---|---|---|---|---|
| slack | github.com/modelcontextprotocol/servers-archived | `src/slack/index.ts` | 9be4674d1ddf8c469e6461a27a337eeb65f76c2e | MIT |
| google_maps | github.com/modelcontextprotocol/servers-archived | `src/google-maps/index.ts` | 9be4674d1ddf8c469e6461a27a337eeb65f76c2e | MIT |
| brave_search | github.com/modelcontextprotocol/servers-archived | `src/brave-search/index.ts` | 9be4674d1ddf8c469e6461a27a337eeb65f76c2e | MIT |
| github | github.com/modelcontextprotocol/servers-archived | `src/github/index.ts, src/github/operations/*.ts` | 9be4674d1ddf8c469e6461a27a337eeb65f76c2e | MIT |
| sqlite | github.com/modelcontextprotocol/servers-archived | `src/sqlite/src/mcp_server_sqlite/server.py` | 9be4674d1ddf8c469e6461a27a337eeb65f76c2e | MIT |
| filesystem | github.com/modelcontextprotocol/servers | `src/filesystem/server.ts` | aeb33c4a7f9761f1428760579209344cbb7cb997 | Apache-2.0 / MIT (repo in transition) |
| weather | github.com/modelcontextprotocol/quickstart-resources | `weather-server-python/weather.py` | 409c14d2fbca3b4d430c082621ae4b8e192ddec6 | Apache-2.0 / MIT (repo in transition) |
| google_calendar | github.com/nspady/google-calendar-mcp | `src/tools/registry.ts` | 52654341ed1a48c235562f61a8d17982bf2bc175 | MIT |
| playwright | github.com/microsoft/playwright-mcp | `README.md (generated tool list)` | 75f4181ec2bb2517c8483f28540f4d7805a589e8 | Apache-2.0 |
| email | github.com/ai-zerolab/mcp-email-server | `mcp_email_server/app.py` | e811ac02fb5b37ae0eeee80de831fde81fae43e5 | BSD-3-Clause |
| home_assistant | github.com/voska/hass-mcp | `app/server.py` | d7ebf0809c1b34f636b05b351fbd0d37e47188e5 | MIT |
| spotify | github.com/varunneal/spotify-mcp | `src/spotify_mcp/server.py` | a854b00b5cd917cb155ee1fa68c77d9cab360998 | MIT |
| obsidian | github.com/MarkusPfundstein/mcp-obsidian | `src/mcp_obsidian/tools.py` | 5ee0b84fa8319fd2fdf0db0ee1febb065e712a15 | MIT |

Notes
- This is a subset of each server's tools.
- Copied word for word: names, tool descriptions, property descriptions. Python docstrings have their common indentation removed.
- `input_schema` is reduced: property name, type, description, enum, array item type, required. Defaults, limits, patterns and nested object fields are left out. Where a schema is built in code (zod, Pydantic, Python signatures) the types are derived from that code, not from a running server's `tools/list`.
- A property built from a union keeps one of its branch descriptions.
- `id` is `<server id>.<name>`. `read_only` is our own label, not copied from the source.
- Where the licence asks for it, the copyright and licence notices are in each repo's LICENSE file at the commit above.
- Two template strings in `filesystem/server.ts` were filled in by us: `${PATH_RULE}` (its literal value) and `${formatSize(MAX_TEXT_READ_BYTES)}` (`4.00 MB`).
