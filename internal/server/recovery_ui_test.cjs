// Run with node --test internal/server/recovery_ui_test.cjs. No dependencies.
const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join } = require("node:path");
const test = require("node:test");
const vm = require("node:vm");

function page() {
  const elements = new Map();
  function element(id) {
    if (!elements.has(id)) elements.set(id, {
      value: "", listeners: {}, classList: { toggle() {} },
      addEventListener(name, fn) { (this.listeners[name] ??= []).push(fn); },
      emit(name, event) { return Promise.all(this.listeners[name].map((fn) => fn(event))); },
      querySelector: element, querySelectorAll: () => [], setAttribute() {}, focus() {},
      replaceChildren() { this.innerHTML = ""; },
      insertAdjacentHTML(_, html) { this.innerHTML += html; }
    });
    return elements.get(id);
  }
  const requests = [];
  const context = vm.createContext({
    document: Object.assign(element("document"), { documentElement: {} }),
    localStorage: { getItem: () => "en", setItem() {} },
    URLSearchParams,
    fetch(url, options) {
      if (url.startsWith("/api/jobs?")) return Response.json([]);
      const { promise, resolve } = Promise.withResolvers();
      requests.push({ url, options, respond: (data) => resolve(Response.json(data)) });
      return promise;
    }
  });
  const html = readFileSync(join(__dirname, "static/index.html"), "utf8");
  for (const [, script] of html.matchAll(/<script src="\/(\w+\.js)">/g)) {
    vm.runInContext(readFileSync(join(__dirname, "static", script), "utf8"), context);
  }
  element("#admin-token").value = "operator";
  return { context, element, requests };
}

function preview(jobId, overrides) {
  return { jobId, digest: "plan-digest", blockers: [], targetServerId: "target",
    steps: [{ action: "deploy", resource: "app", detail: "<img>" }], ...overrides };
}

test("dry run displays cross-organization exclusions without adding them to the selection", () => {
  const { context, element } = page();
  context.renderPlan({ job: { id: "job" }, plan: {
    id: "plan", excludedOtherOrganizations: 3, rows: [{ table: "compose", id: "included" }]
  } });
  assert.match(element("#plan-summary").innerHTML, /Resources from other organizations skipped.*3/);
  assert.equal(context.selectedRows().length, 1);
  context.applyLanguage("ru");
  assert.match(element("#plan-summary").innerHTML, /Пропущено ресурсов других организаций.*3/);
});

test("impact keeps the latest server, distinguishes S3 evidence and escapes server data", async () => {
  const { context, element, requests } = page();
  context.renderServers([
    { id: "local", serverType: "build", serverStatus: "active" },
    { id: "dead", serverType: "deploy", serverStatus: "inactive" },
    { id: "new", serverType: "deploy", serverStatus: "active" },
    { id: "__dokploy_local__" }
  ]);
  const rows = element("#servers-body").innerHTML;
  assert.equal(rows.match(/data-impact=/g).length, 4);
  assert.deepEqual([...rows.matchAll(/data-server-target="([^"]+)"/g)].map((m) => m[1]), ["new", "__dokploy_local__"]);
  const old = context.loadImpact("old");
  const recent = context.loadImpact("A&B");
  assert.equal(requests[1].url, "/api/impact?serverId=A%26B");
  assert.equal(requests[1].options.headers, undefined);
  requests[1].respond({ serverId: "A&B", runtimeStatus: "not_configured", resources: [{
    name: "<img>", assessment: "unverified", backups: [{ latest: "done", storage: "not_configured" }]
  }] });
  await recent;
  requests[0].respond({ serverId: "old", resources: [] });
  await old;
  const output = element("#impact").innerHTML;
  assert.match(output, /SSH is not configured/);
  assert.match(output, /No S3 connector/);
  assert.match(output, /&lt;img&gt;/);
  assert.doesNotMatch(output, /<img>/);
});

test("preview is bound to job, schema and token, failures never unlock RESTORE", async () => {
  const { context, element, requests } = page();
  const panel = element("#recovery-content");
  const old = context.openRecovery("old", "preview");
  const recent = context.openRecovery("new", "preview");
  requests[1].respond(preview("new", { blockers: ["<bad>"] }));
  await recent;
  requests[0].respond(preview("old"));
  await old;
  assert.match(panel.innerHTML, /&lt;bad&gt;/);
  assert.doesNotMatch(panel.innerHTML, /restore-form/);
  for (const invalid of [preview("other"), preview("new", { digest: "" }), preview("new", { steps: [] })]) {
    const pending = context.openRecovery("new", "preview");
    requests.at(-1).respond(invalid);
    await pending;
    assert.doesNotMatch(panel.innerHTML, /restore-form/);
  }
  for (const field of ["#admin-token", "#schema-hash-approval"]) {
    const pending = context.openRecovery("new", "preview");
    await element(field).emit("input");
    requests.at(-1).respond(preview("new"));
    await pending;
    assert.equal(element("#recovery").hidden, true);
  }
});

test("only exact RESTORE submits once and failed recovery remains failed", async () => {
  const { context, element, requests } = page();
  const panel = element("#recovery-content");
  element("#schema-hash-approval").value = "approval";
  const pending = context.openRecovery("job", "preview");
  requests[0].respond(preview("job"));
  await pending;
  assert.match(panel.innerHTML, /restore-form/);
  assert.doesNotMatch(panel.innerHTML, /<img>/);
  const submit = (value) => panel.emit("submit", {
    preventDefault() {}, target: { id: "restore-form", querySelector: () => ({ value }) }
  });
  await submit("RESTORE ");
  assert.equal(requests.length, 1);
  const run = submit("RESTORE");
  await submit("RESTORE");
  assert.equal(requests.length, 2);
  assert.equal(requests[1].url, "/api/recovery/run");
  assert.equal(requests[1].options.headers["X-Migrator-Admin-Token"], "operator");
  assert.deepEqual(JSON.parse(requests[1].options.body), {
    jobId: "job", schemaHashApproval: "approval", digest: "plan-digest", confirmationText: "RESTORE"
  });
  requests[1].respond({ status: "failed", steps: [] });
  await run;
  assert.match(panel.innerHTML, /Failed/);
  assert.doesNotMatch(panel.innerHTML, /Recovery completed|restore-form/);
  const log = context.openRecovery("job", "log");
  assert.equal(requests[2].url, "/api/recovery/status?jobId=job");
  requests[2].respond({ status: "running", steps: [] });
  await log;
  assert.doesNotMatch(panel.innerHTML, /Recovery completed|restore-form/);
});

test("local server impact distinguishes panel backups from service backups", async () => {
  const { context, element, requests } = page();
  context.applyLanguage("ru");
  const pending = context.loadImpact("__dokploy_local__");
  requests[0].respond({
    serverId: "__dokploy_local__", resources: [], runtimeStatus: "observed",
    panel: { backups: [{ id: "panel-copy", kind: "web-server", storage: "found", object: { key: "<key>" } }] }
  });
  await pending;
  const html = element("#impact").innerHTML;
  assert.match(html, /Сначала восстановите панель и её базу PostgreSQL/);
  assert.match(html, /panel-copy/);
  assert.match(html, /&lt;key&gt;/);
});

test("apply locks the selection and exposes preview only after confirmed success", async () => {
  const { context, element, requests } = page();
  context.renderPlan({
    job: { id: "test-job", status: "paused", checkpoint: "dry-run-ready" },
    plan: { id: "p", schemaHash: "hash", sourceServerId: "old", targetServerId: "new",
      rows: [{ table: "compose", id: "id", idColumn: "composeId", oldServerId: "old", newServerId: "new" }] }
  });
  element("#confirmation-text").value = "APPLY";
  const submit = () => element("#apply-form").emit("submit", { preventDefault() {} });
  const pending = submit();
  await submit();
  assert.equal(requests.length, 1);
  assert.equal(requests[0].url, "/api/apply");
  assert.equal(JSON.parse(requests[0].options.body).confirmationText, "APPLY");
  assert.equal(element("#apply-button").disabled, true);
  requests[0].respond({ status: "applied" });
  await pending;
  assert.match(element("#after-apply").innerHTML, /data-recovery-mode="preview"/);
  assert.equal(element("#apply-button").disabled, true);
  context.renderJobs([{ id: "test-job", status: "succeeded", checkpoint: "recovery-reserved" }]);
  assert.match(element("#jobs").innerHTML, /data-recovery-mode="log"/);
  assert.doesNotMatch(element("#jobs").innerHTML, /data-recovery-mode="preview"/);
});

test("uncertain writes stay locked and visible on older pages", () => {
  const { context, element } = page();
  for (const checkpoint of ["apply-retarget-uncertain", "rollback-retarget-uncertain", "rollback-retarget"]) {
    const job = { id: "pending-review", status: "failed", checkpoint };
    context.renderJobs({ jobs: [job], protectedCount: 50, total: 51, offset: 50 });
    assert.match(element("#jobs").innerHTML, /Write outcome unknown/);
    assert.doesNotMatch(element("#jobs").innerHTML, /data-job-delete|data-recovery-mode/);
    context.renderPlan({ job, plan: { id: "pending-plan", rows: [{ id: "a" }] } });
    assert.match(element("#apply-help").textContent, /Do not retry/);
    assert.equal(element("#apply-button").disabled, true);
  }
});

test("a superseded apply cannot launch recovery", () => {
  const { context, element } = page();
  context.renderJobs([{ id: "old", status: "succeeded", checkpoint: "metadata-retarget-superseded" }]);
  assert.match(element("#jobs").innerHTML, /A later job moved resources/);
  assert.doesNotMatch(element("#jobs").innerHTML, /data-recovery-mode/);
});

test("unconfirmed apply stays locked until a fresh job confirms the outcome", async () => {
  const { context, element, requests } = page();
  context.renderPlan({ job: { id: "job", status: "paused" }, plan: { id: "plan", rows: [{ id: "a" }] } });
  element("#confirmation-text").value = "APPLY";
  const submit = () => element("#apply-form").emit("submit", { preventDefault() {} });
  const run = submit();
  requests[0].respond({});
  await run;
  element("#confirmation-text").value = "APPLY";
  await submit();
  assert.equal(requests.length, 1);
  assert.match(element("#apply-help").textContent, /Write outcome unknown/);
});
