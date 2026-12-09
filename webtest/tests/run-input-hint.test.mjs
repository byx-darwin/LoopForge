import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp } from '../lib/load-app.mjs';

const translations = {
  zh: ['任务输入', '例如：实现用户登录接口，并补充单元测试', '写明交付目标，并列出一条可验证的结果。'],
  en: ['Task input', 'e.g. Implement the user login API and add unit tests', 'Describe what you will deliver and one result someone can verify.'],
};

for (const [lang, [label, placeholder, description]] of Object.entries(translations)) {
  test(`manual run task input has localized guidance (${lang})`, async t => {
    const app = await loadApp({ lang });
    t.after(app.close);
    app.evaluate("openRunModal('flow-1')");
    const input = app.document.querySelector('#runInput');
    const hint = app.document.querySelector('#runInputHint');
    const fields = app.document.querySelector('#runModalTaskFields');
    assert.equal(input.labels[0].textContent, label);
    assert.equal(input.placeholder, placeholder);
    assert.equal(input.getAttribute('aria-describedby'), hint.id);
    assert.equal(app.document.querySelectorAll('#runInputHint').length, 1);
    assert.equal(hint.textContent, description);
    assert.ok(fields.contains(hint));
    assert.equal(fields.hidden, false);

    app.evaluate("openRunModal('flow-1', { dependenciesOnly: true })");
    assert.equal(fields.hidden, true);
  });
}
