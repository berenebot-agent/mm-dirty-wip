// Dependency-free check for the Feedback dialog's submit path. Run:
// node tests/feedback-check.cjs
//
// A successful submission shows thanks for the current opening of the dialog.
// Reopening lets the user send again. A failure keeps the typed message.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = fs.readFileSync('internal/httpapp/assets/app.js', 'utf8');
// The feedback block is a top-level section of one IIFE that also holds the
// passkey, dialog and settings modal wiring before and after it. Slice it out
// on its own comment fence so this check needs no DOM for those neighbours.
const marker = source.indexOf('/* The Feedback button');
const fence = source.indexOf('/* The Settings modal', marker);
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
  replaceChild(next, old) {
    const at = this.children.indexOf(old);
    assert.ok(at >= 0, 'replaced node is a child');
    next.parentNode = this;
    old.parentNode = null;
    this.children[at] = next;
  }
  setAttribute(name, value) { this.attributes[name] = String(value); }
  addEventListener(name, fn) { this.handlers[name] = fn; }
  querySelectorAll() { return []; }
  focus() { this.focused = true; }
  showModal() { this.open = true; }
  close() { this.open = false; }
}

function run(response) {
  const form = new Node('FORM');
  form.action = '/ui/feedback';
  const status = new Node('P');
  const submit = new Node('BUTTON');
  const message = new Node('TEXTAREA');
  message.value = 'It broke';
  form.reset = () => { message.value = ''; };
  const counter = new Node('P');
  const open = new Node('BUTTON');
  const dialog = new Node('DIALOG');
  const byId = {
    'feedback-open': open,
    'feedback-dialog': dialog,
    'feedback-form': form,
    'feedback-status': status,
    'feedback-submit': submit,
    'feedback-message': message,
    'feedback-count': counter
  };
  const body = new Node('DIV');
  body.appendChild(form);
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
  function send() {
    let prevented = false;
    const before = sent;
    form.handlers.submit({ preventDefault() { prevented = true; } });
    assert.ok(prevented, 'submit is intercepted');
    assert.equal(sent, before + 1, 'one request per submit');
    return new Promise(resolve => setImmediate(resolve));
  }
  open.handlers.click();
  assert.ok(dialog.open, 'header button opens the dialog');
  return { form, body, status, submit, dialog, open, message, counter, send };
}

(async function () {
  const ok = run({ ok: true, body: { ok: true } });
  await ok.send();
  const thanks = ok.body.children[0];
  assert.notEqual(thanks, ok.form, 'compose form is replaced after a successful send');
  assert.equal(thanks.className, 'feedback-thanks');
  assert.equal(thanks.attributes.role, 'status', 'thanks screen is announced');
  const text = thanks.children.map(c => c.textContent).join(' ');
  assert.match(text, /Thanks/, 'thanks screen greets the sender');
  assert.doesNotMatch(text, /5000|5,000/, 'thanks screen is not the compose form');

  thanks.children[2].children[0].handlers.click();
  assert.equal(ok.dialog.open, false, 'Close dismisses the confirmation');
  ok.open.handlers.click();
  assert.ok(ok.dialog.open);
  assert.equal(ok.body.children[0], ok.form, 'reopening restores the form');
  assert.equal(ok.message.value, '', 'reopened form has a blank message');
  assert.equal(ok.counter.textContent, '0 / 5,000');
  assert.equal(ok.status.textContent, '');
  ok.message.value = 'A second report';
  await ok.send();
  assert.equal(ok.body.children[0].className, 'feedback-thanks', 'the second send also confirms');

  const closed = run({ ok: true, body: { ok: true } });
  const delivery = closed.send();
  closed.dialog.close();
  await delivery;
  assert.equal(closed.body.children[0], closed.form, 'delivery after closing leaves the form in place');
  closed.open.handlers.click();
  assert.equal(closed.message.value, '');

  const failed = run({ ok: false, body: { error: 'Could not send.' } });
  await failed.send();
  failed.dialog.close();
  failed.open.handlers.click();
  assert.equal(failed.body.children[0], failed.form, 'failure keeps the compose form');
  assert.match(failed.status.textContent, /Could not send/);
  assert.equal(failed.message.value, 'It broke');
  assert.equal(failed.submit.disabled, false, 'submit is usable again after a failure');

  process.stdout.write('feedback check: ok\n');
})().catch(err => {
  process.stderr.write(String(err && err.stack ? err.stack : err) + '\n');
  process.exit(1);
});
