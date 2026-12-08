package web

import (
	"os"
	"os/exec"
	"testing"
)

func TestChatGPTPlanRowVisibleWithCredentialStyles(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if _, err := os.Stat("../chatbot/node_modules/jsdom"); err != nil {
		t.Skip("chatbot JS test dependencies not installed")
	}
	const script = `
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { JSDOM } = require('../chatbot/node_modules/jsdom');
const code = fs.readFileSync('app/workbench.js', 'utf8');
const css = fs.readFileSync('platform.css', 'utf8');
const hideEmptyRows = css.split('\n').find(line => line.startsWith('.credential-rows:not(:has('));
assert(hideEmptyRows);
const dom = new JSDOM('<style>' + hideEmptyRows + '</style><div id="panel"><div class="credential-rows" data-chatgpt-plan hidden></div></div>');
const start = code.indexOf('async function loadChatGPTPlan(');
const end = code.indexOf('async function runChatGPTPlanAction(', start);
assert(start >= 0 && end > start);
const render = new Function('api', 'credentialUI', 'lfT', 'escapeHTML', 'credentialLogo', 'credentialKind', 'hydrateCredentialIcons',
  code.slice(start, end) + '\nreturn loadChatGPTPlan;')(
    async () => ({enabled: true, status: {mode: 'api_key', connected: false}}),
    () => ({}), text => text, String, () => '', () => ({}), () => {});
(async () => {
  await render(dom.window.document.querySelector('#panel'));
  const row = dom.window.document.querySelector('[data-chatgpt-plan]');
  assert.equal(row.querySelector('button').textContent, 'Continue with ChatGPT');
  assert.notEqual(dom.window.getComputedStyle(row).display, 'none', 'subscription row is hidden by credential CSS');
})().catch(error => { console.error(error); process.exitCode = 1; });
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("subscription settings visibility: %v\n%s", err, output)
	}
}
