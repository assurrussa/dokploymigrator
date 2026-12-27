// Reports are read-only. Keep the selected request identity separate from the DOM
// so a late response cannot replace a newer selection or unlock an old preview.
const impactPanel = document.querySelector("#impact");
const recoveryPanel = document.querySelector("#recovery");
const recoveryContent = document.querySelector("#recovery-content");
const afterApply = document.querySelector("#after-apply");
let impactView = null;
let recoveryView = null;
let restoring = false;

function phrase(ru, en) {
  return currentLang === "ru" ? ru : en;
}

function readable(labels, key) {
  return Object.hasOwn(labels, key) ? phrase(...labels[key]) : key || t("noLastSeen");
}

const assessments = {
  at_risk: ["Риск потери данных", "Data at risk"],
  manual: ["Вручную", "Manual recovery"],
  unknown: ["Недостаточно данных", "Unknown"],
  unverified: ["Копия не проверена", "Backup unverified"],
  candidate: ["Есть кандидат для восстановления", "Restore candidate"],
  redeploy: ["Повторное развёртывание", "Redeploy"]
};

const actions = {
  at_risk: ["Найдите актуальную копию всех данных до переключения.", "Find a current backup of all data before cutover."],
  manual: ["Подготовьте отдельную процедуру переноса данных.", "Prepare a separate data migration procedure."],
  unknown: ["Проверьте хранилища и конфигурацию сервиса вручную.", "Check storage and service configuration manually."],
  unverified: ["Сверьте объект в S3 с успешным заданием.", "Match the S3 object to the successful job."],
  candidate: ["Проверьте шаги и ограничения в предпросмотре после APPLY.", "Review steps and blockers in the preview after APPLY."],
  redeploy: ["Проверьте образ, переменные окружения и внешние зависимости.", "Check the image, environment and external dependencies."]
};

const risks = {
  runtime_unknown: ["Не удалось подтвердить подключения контейнеров.", "Container mounts are unknown."],
  dns: ["Проверьте DNS, маршрутизацию и TLS после переключения.", "Check DNS, routing and TLS after cutover."],
  bind: ["Скопируйте данные из каталогов хоста.", "Copy data from host bind mounts."],
  file: ["Перенесите подключённые файлы.", "Transfer mounted files."],
  mount_unknown: ["Проверьте неизвестный тип подключения.", "Inspect unrecognized mounts."],
  mismatch: ["Имя тома в задании не совпадает с Docker.", "Backup volume does not match Docker."],
  database_mismatch: ["Имя БД в задании не совпадает с сервисом.", "Backup database does not match the service."],
  postgres_storage: ["Проверьте том данных PostgreSQL и все дополнительные подключения. Дамп покрывает только указанную БД.", "Check the PostgreSQL data volume and additional mounts. A dump covers only its selected database."],
  postgres_parent: ["Есть анонимный родительский том PostgreSQL. Проверьте данные вне каталога БД отдельно.", "An anonymous PostgreSQL parent volume is present. Check files outside the database directory separately."],
  uncovered_volume: ["Для тома нет активного задания.", "A volume has no active backup job."],
  manual_data: ["Проверьте вручную SQL-дамп БД в Compose или конфликт нескольких копий базы.", "Manually review the Compose database SQL dump or conflicting database backups."],
  manual_database: ["Восстановите эту СУБД вручную.", "Restore this database engine manually."],
  run_failed: ["Последний запуск не завершился успешно.", "The latest run did not succeed."],
  encrypted: ["Для зашифрованной копии нужна расшифровка.", "The backup requires decryption."],
  stale: ["Нет подтверждённого успеха за последние 48 часов.", "No confirmed success within 48 hours."],
  storage_unverified: ["Наличие подходящей копии в S3 не подтверждено.", "No matching S3 backup confirmed."],
  no_backup: ["Нет подходящего активного задания резервного копирования.", "No suitable active backup job."]
};

const storageLabels = {
  found: ["Найден объект", "Object found"],
  disabled: ["Задание отключено", "Job disabled"],
  no_success: ["Нет успешного запуска", "No successful run"],
  not_configured: ["Для этого хранилища не настроено подключение S3", "No S3 connector for this destination"],
  missing: ["Нет подходящего объекта", "No matching object"],
  unverified: ["Не удалось проверить объект", "Object check inconclusive"]
};

const runtimeLabels = {
  observed: ["Docker проверен по SSH", "Docker inspected over SSH"],
  not_configured: ["SSH не настроен. Доступны только сведения Dokploy и результаты проверки хранилищ.", "SSH is not configured. Only Dokploy and storage checks are available."],
  unreachable: ["Не удалось проверить Docker по SSH.", "Docker inspection over SSH failed."],
  address_unverified: ["Адрес SSH не подтверждён в Dokploy.", "Could not verify the SSH address in Dokploy."],
  invalid: ["Не удалось прочитать ответ Docker.", "Could not parse Docker output."]
};

function mountList(mounts) {
  return (mounts || []).map((m) => `<div><code>${escapeHTML(m.type)}</code> ${escapeHTML(m.name)} → ${escapeHTML(m.path)}</div>`).join("") || "—";
}

function backupHTML(backup) {
  const object = backup.object;
  const name = [backup.kind, backup.serviceName, backup.volume, backup.database, backup.customName || backup.backupName].filter(Boolean).join(" · ");
  return `<div class="backup">
    <strong>${escapeHTML(name)}</strong> <code>${escapeHTML(backup.id)}</code>
    <span class="status ${backup.enabled ? "muted" : "warn"}">${backup.enabled ? phrase("Включено", "Enabled") : phrase("Отключено", "Disabled")}</span>
    <p>${phrase("Последний запуск", "Latest run")} · ${escapeHTML(backup.latest || t("noLastSeen"))}</p>
    <p>${phrase("Успех", "Last success")} · ${formatLastSeen(backup.lastSuccess)} &nbsp; ${phrase("Сбой или отмена", "Failure or cancellation")} · ${formatLastSeen(backup.lastFailure)}</p>
    <p>S3 · ${escapeHTML(backup.destination)} · <strong>${escapeHTML(readable(storageLabels, backup.storage))}</strong></p>
    ${object ? `<code>${escapeHTML(object.key)}</code><p>${escapeHTML(object.size)} B · ${formatLastSeen(object.lastModified)}</p>` : ""}
  </div>`;
}

function findingHTML(item) {
  const issues = item.issues || [];
  const kind = item.assessment === "at_risk" ? "error" : ["candidate", "redeploy"].includes(item.assessment) ? "muted" : "warn";
  const location = [item.project, item.environment, item.name || item.appName].filter(Boolean).join(" / ");
  return `<details class="finding" ${kind === "error" ? "open" : ""}>
    <summary>${escapeHTML(location)} <code>${escapeHTML(item.kind)}</code>
      <span class="status ${kind}">${escapeHTML(readable(assessments, item.assessment))}</span></summary>
    <p class="muted-code">${escapeHTML([item.appName, item.id, item.database].filter(Boolean).join(" · "))}</p>
    <p><strong>${escapeHTML(readable(actions, item.assessment))}</strong></p>
    <ul>${issues.map((issue) => `<li>${escapeHTML(readable(risks, issue))}</li>`).join("")}</ul>
    <dl>
      <dt>${phrase("Домены", "Domains")}</dt><dd>${escapeHTML((item.domains || []).join(", ") || "—")}</dd>
      <dt>${phrase("Подключения Dokploy", "Dokploy mounts")}</dt><dd>${mountList(item.mounts)}</dd>
      <dt>${phrase("Подключения Docker", "Runtime mounts")}</dt><dd>${issues.includes("runtime_unknown") ? escapeHTML(t("noLastSeen")) : mountList(item.runtime)}</dd>
    </dl>
    <strong>${phrase("Задания резервного копирования", "Backup jobs")}</strong>
    ${(item.backups || []).map(backupHTML).join("") || `<p>${phrase("Заданий нет.", "No jobs.")}</p>`}
  </details>`;
}

function panelImpactHTML(report) {
  if (report.serverId !== LOCAL_SERVER_ID) return "";
  const backups = report.panel?.backups;
  return `<section class="panel-risk"><strong>${phrase("Под угрозой и сама панель Dokploy", "The Dokploy control panel is also at risk")}</strong>
    <p>${phrase("Сначала восстановите панель и её базу PostgreSQL. Затем проверьте привязки и переходите к восстановлению пользовательских данных и сервисов. Сохраните копию панели вне этого сервера.", "Restore the panel and its PostgreSQL database first. Then check bindings before recovering user data and services. Keep a panel backup off this server.")}</p>
    <h3>${phrase("Копии панели", "Panel backups")}</h3>
    ${Array.isArray(backups) ? backups.map(backupHTML).join("") || `<p>${phrase("Заданий нет.", "No jobs.")}</p>`
      : `<p>${phrase("Нет сведений о копиях панели.", "Panel backup data is unavailable.")}</p>`}
  </section>`;
}

function renderImpact() {
  if (!impactView) {
    impactPanel.hidden = true;
    impactPanel.replaceChildren();
    return;
  }
  impactPanel.hidden = false;
  const { id, report, error } = impactView;
  impactPanel.innerHTML = `<div class="panel-heading"><div><h2>${t("impactButton")}</h2>
    <p>${escapeHTML(displayServerID(id))}</p></div>
    <button class="secondary compact" type="button" data-close-impact>${t("close")}</button></div>`;
  if (!report) {
    impactPanel.insertAdjacentHTML("beforeend", error ? `<p class="problem">${escapeHTML(error)}</p>` : `<p>${t("scanRunning")}</p>`);
    return;
  }
  const resources = report.resources;
  const summary = Object.keys(assessments).map((key) => {
    const count = resources.filter((r) => r.assessment === key).length;
    return count ? `<div><span class="metric">${count}</span>${readable(assessments, key)}</div>` : "";
  }).join("");
  impactPanel.insertAdjacentHTML("beforeend", `
    <p>${formatLastSeen(report.checkedAt)} · ${escapeHTML(readable(runtimeLabels, report.runtimeStatus))}</p>
    ${panelImpactHTML(report)}
    <div class="summary findings-summary">${summary || phrase("Нет привязанных сервисов.", "No attached services.")}</div>
    <p>${phrase("Успешное задание подтверждает только завершение операции в Dokploy. Совпадение в S3 подтверждает наличие объекта. Пригодность копии проверяют пробным восстановлением.", "A successful job records completion in Dokploy. An S3 match confirms that an object exists. Test a restore to verify the backup.")}</p>
    ${resources.map(findingHTML).join("")}`);
}

function clearImpact() {
  impactView = null;
  renderImpact();
}

async function loadImpact(id) {
  const view = { id };
  impactView = view;
  renderImpact();
  impactPanel.focus();
  try {
    const data = await requestJSON(`/api/impact?serverId=${encodeURIComponent(id)}`, { cache: "no-store" });
    if (data?.serverId !== id || !Array.isArray(data.resources)) throw new Error(t("invalidResponse"));
    view.report = data;
  } catch (err) {
    view.error = err.message;
  }
  if (view === impactView) renderImpact();
}

impactPanel.addEventListener("click", (event) => {
  if (event.target.closest("[data-close-impact]")) clearImpact();
});

const recoveryActions = {
  deploy_postgres: ["Развернуть PostgreSQL", "Deploy PostgreSQL"],
  restore_postgres: ["Восстановить PostgreSQL", "Restore PostgreSQL"],
  restore_volume: ["Восстановить том", "Restore volume"],
  deploy: ["Развернуть сервис", "Deploy service"],
  verify: ["Проверить сервис", "Verify service"],
  check_domain: ["Проверить домен", "Check domain"]
};

const recoveryStatuses = {
  completed: ["Восстановление завершено", "Recovery completed"],
  running: ["Выполняется", "Running"],
  failed: ["Ошибка", "Failed"],
  done: ["Готово", "Done"]
};

function recoveryButton(job) {
  if (!job) return "";
  const log = job.checkpoint === "recovery-reserved";
  if (!log && (job.status !== "succeeded" || job.checkpoint !== "metadata-retarget-complete")) return "";
  return `<button type="button" class="secondary compact" data-recovery-job="${escapeHTML(job.id)}"
    data-recovery-mode="${log ? "log" : "preview"}" ${restoring ? "disabled" : ""}>${t(log ? "recoveryLog" : "previewButton")}</button>`;
}

function recoverySteps(steps) {
  if (!steps?.length) return "";
  return `<ol class="recovery-steps">${steps.map((step) => `
    <li><strong>${escapeHTML(readable(recoveryActions, step.action))}</strong>
      ${step.status ? `<span class="status ${step.status === "done" ? "ok" : step.status === "failed" ? "error" : "warn"}">${escapeHTML(readable(recoveryStatuses, step.status))}</span>` : ""}
      <div><code>${escapeHTML(step.resource)}</code> ${escapeHTML(step.detail)}</div></li>`).join("")}</ol>`;
}

function readyToRestore(view) {
  const data = view?.preview;
  return !restoring && !!data && data.jobId === view.jobId && !!data.targetServerId &&
    typeof data.digest === "string" && !!data.digest.trim() && data.blockers.length === 0 &&
    data.steps.length > 0 && data.steps.every((step) => Object.hasOwn(recoveryActions, step.action)) &&
    schemaHashInput.value.trim() === view.schemaHashApproval && !!adminToken();
}

function renderRecovery() {
  afterApply.innerHTML = recoveryButton(currentJob);
  recoveryPanel.hidden = !recoveryView;
  document.querySelector("#close-recovery").disabled = restoring;
  if (!recoveryView) {
    recoveryContent.replaceChildren();
    return;
  }
  const { jobId, preview, log, error, mode, schemaHashApproval } = recoveryView;
  const job = `<p>Job · <code>${escapeHTML(jobId)}</code></p>`;
  const warning = `<div class="notice">${phrase("После запуска откат привязок запрещён. Восстановление может частично изменить данные и запустить сервисы на целевом сервере.", "Starting recovery permanently disables metadata rollback. Recovery may partially change data and start services on the target.")}</div>`;
  const reconcile = `<p class="problem">${phrase("Если выполнение прервалось или завершилось ошибкой, не повторяйте запуск. Сверьте журнал с фактическими томами, базами и сервисами на целевом сервере. Проверьте последний начатый шаг вручную.", "If execution stopped or failed, do not retry. Reconcile the log with actual volumes, databases and services on the target. Check the last started step manually.")}</p>`;
  if (error) {
    recoveryContent.innerHTML = `${job}<p class="problem">${escapeHTML(error)}</p>
      ${mode === "run" || mode === "log" ? reconcile : ""}`;
    return;
  }
  if (log) {
    const ok = log.status === "completed" && log.steps?.length > 0 && log.steps.every((step) => step.status === "done");
    const running = log.status === "running";
    const label = ok || running || log.status === "failed" ? readable(recoveryStatuses, log.status) : t("invalidResponse");
    recoveryContent.innerHTML = `${job}${warning}
      <div class="row-actions"><span class="status ${ok ? "ok" : running ? "warn" : "error"}">${escapeHTML(label)}</span>
      <button type="button" class="secondary compact" data-recovery-job="${escapeHTML(jobId)}" data-recovery-mode="log">${t("refresh")}</button></div>
      ${ok ? "" : reconcile}
      ${recoverySteps(log.steps)}`;
    return;
  }
  if (!preview) {
    recoveryContent.innerHTML = `${job}${restoring ? warning : ""}<p>${restoring ? phrase("Восстановление запущено. Дождитесь результата.", "Recovery started. Wait for the result.") : t("statusRunning")}</p>`;
    return;
  }
  const blockers = preview.blockers;
  recoveryContent.innerHTML = `${job}
    <p>${t("target")} · <code>${escapeHTML(displayServerID(preview.targetServerId))}</code></p>
    <p>schemaHash · <code>${escapeHTML(schemaHashApproval || "MIGRATOR_SCHEMA_ALLOWLIST")}</code></p>
    ${blockers.length ? `<div class="problem"><strong>${phrase("Запуск заблокирован", "Recovery blocked")}</strong>
      <ul>${blockers.map((reason) => `<li>${escapeHTML(reason)}</li>`).join("")}</ul></div>` : ""}
    ${recoverySteps(preview.steps)}
    ${warning}
    ${readyToRestore(recoveryView) ? `<p class="muted-code">Digest · ${escapeHTML(preview.digest)}</p>
      <form id="restore-form"><label><span>${phrase("Введите ровно RESTORE для запуска", "Type RESTORE exactly to start")}</span>
      <input id="restore-confirmation" autocomplete="off" spellcheck="false" required></label>
      <button type="submit" class="danger" disabled>${phrase("Запустить восстановление", "Start recovery")}</button></form>`
      : blockers.length ? "" : `<p class="problem">${t("invalidResponse")}</p>`}`;
}

function closeRecovery() {
  if (restoring) return;
  recoveryView = null;
  renderRecovery();
}

function postRecovery(path, payload) {
  return requestJSON(`/api/recovery/${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Migrator-Admin-Token": adminToken() },
    body: JSON.stringify(payload)
  });
}

async function openRecovery(jobId, mode) {
  if (restoring || applying) return;
  const schemaHashApproval = schemaHashInput.value.trim();
  const view = { jobId, mode, schemaHashApproval };
  recoveryView = view;
  renderRecovery();
  recoveryPanel.focus();
  try {
    if (mode === "log") {
      const data = await requestJSON(`/api/recovery/status?jobId=${encodeURIComponent(jobId)}`, { cache: "no-store" });
      if (!data?.status || !Array.isArray(data.steps) || (data.jobId && data.jobId !== jobId)) throw new Error(t("invalidResponse"));
      view.log = data;
    } else {
      if (!adminToken()) throw new Error(t("needsToken"));
      const data = await postRecovery("preview", { jobId, schemaHashApproval });
      if (data?.jobId !== jobId || !Array.isArray(data.blockers) || !Array.isArray(data.steps)) throw new Error(t("invalidResponse"));
      view.preview = data;
    }
  } catch (err) {
    view.error = err.message;
  }
  if (view === recoveryView) renderRecovery();
}

document.addEventListener("click", (event) => {
  const button = event.target.closest("[data-recovery-job]");
  if (button) openRecovery(button.dataset.recoveryJob, button.dataset.recoveryMode);
});
document.querySelector("#close-recovery").addEventListener("click", closeRecovery);
recoveryContent.addEventListener("input", (event) => {
  if (event.target.id === "restore-confirmation") {
    event.target.form.querySelector("button").disabled = event.target.value !== "RESTORE" || !readyToRestore(recoveryView);
  }
});

recoveryContent.addEventListener("submit", async (event) => {
  event.preventDefault();
  const confirmationText = event.target.querySelector("#restore-confirmation")?.value;
  if (event.target.id !== "restore-form" || !readyToRestore(recoveryView) || confirmationText !== "RESTORE") return;
  const { jobId, schemaHashApproval, preview } = recoveryView;
  const view = { jobId, mode: "run" };
  recoveryView = view;
  restoring = true;
  planRequest++;
  clearImpact();
  renderRecovery();
  updateApplyState();
  if (currentJobsPage) renderJobs(currentJobsPage);
  try {
    const data = await postRecovery("run", { jobId, schemaHashApproval, digest: preview.digest, confirmationText });
    if (!data?.status || !Array.isArray(data.steps) || (data.jobId && data.jobId !== jobId)) throw new Error(t("invalidResponse"));
    view.log = data;
    if (currentJob?.id === jobId) currentJob.checkpoint = "recovery-reserved";
  } catch (err) {
    view.error = err.message;
  } finally {
    restoring = false;
    renderRecovery();
    updateApplyState();
    fetchJobs();
  }
});
