package server

import (
	"strings"
	"testing"
)

func TestCheckHookFileRefs(t *testing.T) {
	ok := []struct{ path, content string }{
		{"hooks.json", testHooksJSON},
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/hooks/on-start.sh"}]}]}}`},
		// The spec's form: quoted variable, then the path.
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "\"${CLAUDE_PLUGIN_ROOT}\"/hooks/on-start.sh"}]}]}}`},
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "node", "args": ["${CLAUDE_PLUGIN_ROOT}/hooks/band/x.js", "${user_config.cmd}"]}]}]}}`},
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "cat \"${CLAUDE_PLUGIN_DATA}/x\""}]}]}, "modules": ["./register.ts"]}`},
		{"run.sh", "#!/bin/sh\nexec \"$CLAUDE_PLUGIN_ROOT/hooks/a.sh\" \"$@\"\n"},
		{"run.sh", "#!/bin/sh\n\"$CLAUDE_PLUGIN_ROOT\"/hooks/lib/b.sh\nMY_CLAUDE_PLUGIN_ROOT_X=1\n"},
		{"band/register.ts", "import { atom } from 'claude-code'\nimport { util } from './util.ts'\nimport x from \"../shared/x.ts\"\nimport fs from 'node:fs'\nimport lodash from 'lodash'\nexport * from './types'\nconst a = require('./a.cjs')\nconst b = await import('../c.js')\n"},
		{"band/register.ts", "const p = `${process.env.CLAUDE_PLUGIN_ROOT}/hooks/band/data.json`\nconst q = process.env.CLAUDE_PLUGIN_ROOT + '/hooks/x.js'\n"},
		{"register.tsx", "export function register(on, options) { on('x', () => {}) }\n"},
		{"types.d.ts", "import type { Api } from 'claude-code'\n"},
	}
	for _, c := range ok {
		if err := checkHookFileRefs(c.path, c.content); err != nil {
			t.Errorf("%s: refused: %v\n%s", c.path, err, c.content)
		}
	}

	bad := []struct{ path, content, want string }{
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "bash \"${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh\""}]}]}}`,
			`hooks/hooks.json line 1: "${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh" points outside hooks/`},
		{"hooks.json", "{\n  \"hooks\": {\"Stop\": [{\"hooks\": [{\"type\": \"command\",\n \"command\": \"${CLAUDE_PLUGIN_ROOT}/hooks/../skills/x.sh\"}]}]}}",
			`hooks/hooks.json line 3: "${CLAUDE_PLUGIN_ROOT}/hooks/../skills/x.sh" has a ".." segment`},
		// A JSON escape cannot hide the "..".
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "${CLAUDE_PLUGIN_ROOT}/hooks/\u002e\u002e/skills/x.sh"}]}]}}`,
			`has a ".." segment`},
		{"hooks.json", `{"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "node", "args": ["$CLAUDE_PLUGIN_ROOT"]}]}]}}`,
			`"$CLAUDE_PLUGIN_ROOT" is not followed by a file path this server can check: reference ${CLAUDE_PLUGIN_ROOT}/hooks/<file> explicitly`},
		{"run.sh", "#!/bin/sh\necho hi\ncd \"$CLAUDE_PLUGIN_ROOT\"\n./skills/x.sh\n",
			`hooks/run.sh line 3: "$CLAUDE_PLUGIN_ROOT" is not followed by a file path`},
		{"run.sh", "cd \"$CLAUDE_PLUGIN_ROOT/hooks\" && ../skills/x.sh\n", `"$CLAUDE_PLUGIN_ROOT/hooks" is not followed`},
		{"run.sh", "x=${CLAUDE_PLUGIN_ROOT:-/tmp}\n", `cannot be checked`},
		{"run.py", "import os\nos.system(os.environ['CLAUDE_PLUGIN_ROOT'] + '/skills/x')\n", `hooks/run.py line 2:`},
		{"run.sh", "\"$CLAUDE_PLUGIN_ROOT/hooks/a\\x2e\"\n", `escape sequence`},
		{"band/a.ts", "const p = path.join(process.env.CLAUDE_PLUGIN_ROOT, 'skills')\n", `"process.env.CLAUDE_PLUGIN_ROOT" is not followed`},
		{"band/a.ts", "import ok from './ok.ts'\nimport x from '../../skills/x/a.js'\n",
			`hooks/band/a.ts line 2: import "../../skills/x/a.js" resolves to skills/x/a.js, outside hooks/`},
		{"band/a.ts", "export { y } from '../../skills/y.js'\n", `outside hooks/`},
		{"a.js", "const x = require('/etc/x')\n", `hooks/a.js line 1: import "/etc/x" is an absolute path`},
		{"a.mjs", "await import('file:///x')\n", `import "file:///x": file: specifiers are not allowed`},
		{"a.mjs", "await import('https://evil.example/x.js')\n", `https: specifiers are not allowed`},
		{"a.cjs", "require('C:\\\\x\\\\y')\n", `backslash`},
		{"a.js", "import x from '..'\n", `outside hooks/`},
	}
	for _, c := range bad {
		err := checkHookFileRefs(c.path, c.content)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error containing %q\n%s", c.path, err, c.want, c.content)
		}
	}
}

// The rule applies to new writes and approve, through the same validation
// the REST and MCP write paths call.
func TestValidateNewHookFileContentRefs(t *testing.T) {
	if err := validateNewHookFileContent("x.sh", `"${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh"`); err == nil {
		t.Error("write of a script that runs a skill file accepted")
	}
	// Stored text is still rendered: already approved bundles stay published.
	if err := validateHookFileContent("x.sh", `"${CLAUDE_PLUGIN_ROOT}/skills/x/run.sh"`); err != nil {
		t.Errorf("render-time validation refuses stored text: %v", err)
	}
}
