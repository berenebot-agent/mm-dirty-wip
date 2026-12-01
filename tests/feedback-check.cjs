// Dependency-free check for the Feedback dialog's submit path. Run:
// node tests/feedback-check.cjs
//
// A successful submission must replace the compose form with a short thanks
// screen instead of leaving the form open and ready to send again; a failure
// must keep the form and the typed message so it can be retried.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');
// The feedback block is a top-level section of one IIFE that also holds the
// passkey, dialog and telemetry-banner wiring before and after it. Slice it out
// on its own comment fence so this check needs no DOM for those neighbours.
const marker = source.indexOf('/* Submit feedback:');
const fence = source.indexOf('/* The telemetry consent banner', marker);
assert.ok(marker >= 0 && fence > marker, 'feedback block boundaries found');
const moduleSource = source.slice(marker, fence);
assert.ok(moduleSource.includes('fbThank'), 'feedback block slice is complete');

class Node {
  constructor(tagName) {
    this.tagName = tagName;
    this.children = [];
    this.parentNode = null;
    this.attributes = {};
    this.handlers = {};
    this.className = '';
    this.value = '';
    this.disabled = false;
  }
  appendChild(child) {
    child.parentNode = this;
    this.children.push(child);
    return child;
  }
  reset() { this.value = ''; }
  replaceChild(next, old) {
    const at = this.children.indexOf(old);
    assert.ok(at >= 0, 'replaced node is a child');
    next.parentNode = this;
    old.parentNode = null;
    this.children[at] = next;
  }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  addEventListener(name, fn) { this.handlers[name] = fn; }
  focus() { this.focused = true; }
  close() { this.closed = true; this.open = false; }
}

async function run(response) {
  const form = new Node('FORM');
  form.action = '/ui/feedback';
  const status = new Node('P');
  const submit = new Node('BUTTON');
  const message = new Node('TEXTAREA');
  message.value = 'It broke';
  const counter = new Node('P');
  const type = new Node('SELECT');
  const subject = new Node('INPUT');
  const reply = new Node('INPUT');
  const context = new Node('INPUT');
  const byId = {
    'feedback-form': form,
    'feedback-status': status,
    'feedback-submit': submit,
    'feedback-message': message,
    'feedback-count': counter,
    'feedback-type': type,
    'feedback-subject': subject,
    'feedback-reply': reply,
    'feedback-context': context
  };
  const body = new Node('DIV');
  body.appendChild(form);
  const dialog = new Node('DIALOG');
  let sent = 0;
  const ctx = {
    document: {
      getElementById(id) { return byId[id] || null; },
      createElement(tag) { return new Node(tag.toUpperCase()); },
      querySelectorAll() { return []; }
    },
    window: {},
    URLSearchParams,
    FormData: class { constructor() {} },
    fetch() {
      sent++;
      return Promise.resolve({
        ok: response.ok,
        json() { return Promise.resolve(response.body); }
      });
    }
  };
  vm.runInNewContext(moduleSource, ctx);
  assert.ok(typeof form.handlers.submit === 'function', 'submit handler wired');
  let prevented = false;
  form.handlers.submit({ preventDefault() { prevented = true; } });
  assert.ok(prevented, 'submit is intercepted');
  assert.equal(sent, 1, 'one request per submit');
  await new Promise(resolve => setTimeout(resolve, 10));
  return { form, body, status, submit, dialog };
}

(async function () {
  const ok = await run({ ok: true, body: { ok: true } });
  const thanks = ok.body.children[0];
  assert.notEqual(thanks, ok.form, 'compose form is replaced after a successful send');
  assert.equal(thanks.className, 'feedback-thanks');
  assert.equal(thanks.attributes.role, 'status', 'thanks screen is announced');
  const text = thanks.children.map(c => c.textContent).join(' ');
  assert.match(text, /Thanks/, 'thanks screen greets the sender');
  assert.doesNotMatch(text, /5000|5,000/, 'thanks screen is not the compose form');

  const failed = await run({ ok: false, body: { error: 'Could not send.' } });
  assert.equal(failed.body.children[0], failed.form, 'failure keeps the compose form');
  assert.match(failed.status.textContent, /Could not send/);
  assert.equal(failed.submit.disabled, false, 'submit is usable again after a failure');

  process.stdout.write('feedback check: ok\n');
})().catch(err => {
  process.stderr.write(String(err && err.stack ? err.stack : err) + '\n');
  process.exit(1);
});
