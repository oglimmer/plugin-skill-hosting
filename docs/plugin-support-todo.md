# Plugin support: open work

What is still missing so that the marketplace can host most Claude Code
plugins as they are. Spec: https://code.claude.com/docs/en/plugins-reference

## Next steps (ponytail band)

- [x] Release and deploy the mod + userConfig support.
- [x] Upload the ponytail band to the hosted plugin: `hooks/band/*.ts(x)` and a
      `hooks/hooks.json` with `"modules": ["./band/register.tsx"]`.
- [x] Set ponytail's `userConfig` (ledger, webhookUrl, webhookToken, sendNames),
      license `MIT`, homepage and author URL `https://github.com/DietrichGebert/ponytail`.
- [x] Admin approves the ponytail hooks on the plugin page ("hooks" tab).
- [ ] Release and deploy `types` support, then set ponytail's types to
      `./hooks/band/types.d.ts` (`claude plugin validate` fails without it:
      "ponytail.band is not declared").
- [ ] Run the Playwright e2e tests (`e2e/`) against the new plugin edit form.

## Plugin parts the server cannot host yet

- [ ] Slash commands (`commands/`, manifest `commands`).
- [ ] Output styles (`output-styles/`, manifest `outputStyles`).
- [ ] LSP servers (`.lsp.json`, manifest `lspServers`).
- [ ] Local (stdio) MCP servers. Only remote http/sse servers are supported.
      A stdio server runs a command on every user's machine, so it needs the
      same admin review as hooks.
- [ ] Monitors, themes, evals (manifest `experimental`).
- [ ] Workflows (`workflows/`, manifest `workflows`).
- [ ] Channels (manifest `channels`).
- [ ] Plugin dependencies (manifest `dependencies`) and the Claude Code version
      range (manifest `engines`).
- [x] Mod type declarations (manifest `types`), as a hook file under `hooks/`.
      The default `types/index.d.ts` (outside `hooks/`) is not supported.
- [ ] Extra skill folders (manifest `skills`). Only `skills/` is used now.
- [ ] Binary hook files. Hook files must be text so that an admin can read them.

## Import tool (`backend/cmd/import-plugin`)

- [ ] Import `agents/*.md` (the REST API exists: `POST /api/plugins/{name}/agents`).
- [ ] Import the remote servers of `.mcp.json` (`POST /api/plugins/{name}/mcp-servers`).
- [ ] Import every new part above once the server supports it.

## Smaller items

- [ ] New-plugin form: add display name, author URL, keywords and settings
      (now these can be set only after the plugin is created).
- [ ] External git mirror: check that the mirror's `marketplace.json` entries
      are valid with the new fields (keywords, author URL).
