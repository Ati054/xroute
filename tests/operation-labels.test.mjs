import assert from "node:assert/strict";
import test from "node:test";
import { operationLabel, operationOutcomeTone } from "../app/operation-labels.ts";
import { projectRootFromContainer } from "../app/storage-root.ts";
import { subscriptionAuditDetail, subscriptionSkipDetail } from "../app/subscription-diagnostics.ts";

test("subscription history displays verified counters and safe provider failures", () => {
  const detail = (details, locale = "en") => subscriptionAuditDetail({ action: "subscriptions.refresh", details }, locale);
  assert.equal(detail({ nodes: 7, skipped_nodes: 2, invalid_xray_reality: 1 }), "Nodes imported: 7 · Nodes skipped: 2 · Invalid REALITY settings: 1");
  assert.equal(detail({ nodes: 0 }), "Nodes imported: 0");
  for (const locale of ["ru", "en", "fa", "zh-Hans", "zh-Hant"]) {
    const translated = detail({ error_code: "invalid_xray_reality" }, locale);
    assert.match(translated, /\(invalid_xray_reality\)$/);
    if (locale !== "ru") assert.doesNotMatch(translated, /[А-Яа-я]/);
  }
  assert.match(detail({ error_code: "upstream_http_403" }), /\(upstream_http_403\)$/);
  assert.match(detail({ error_type: "source_changed" }), /\(source_changed\)$/);
  assert.equal(detail({ error_code: "upstream_http_403?token=private", message: "private", nodes: "private", invalid_xray_reality: -1 }), "");
  assert.equal(detail({ error_code: "constructor" }), "");
  assert.equal(subscriptionAuditDetail({ action: "apply", details: { nodes: 12 } }, "en"), "");
});

test("subscription diagnostics show overlapping reasons without displaying source content", () => {
  const details = { skipped_nodes: 3, invalid_xray_reality: 1, skip_reasons: {
    reality_key: 1, reality_short_id: 1, unsupported_transport: 1, outbound_dependency: 1, unknown: "private",
  } };
  assert.equal(subscriptionSkipDetail(details, "en"), "Nodes skipped: 3 · Invalid REALITY key: 1 · Invalid REALITY shortId: 1 · Unsupported transport: 1 · Requires another proxy node: 1");
  for (const locale of ["fa", "zh-Hans", "zh-Hant"]) assert.doesNotMatch(subscriptionSkipDetail(details, locale), /[А-Яа-я]|private/);
  assert.equal(subscriptionSkipDetail({ skipped_nodes: 0, skip_reasons: { reality_key: "private", unsupported_transport: -1 } }, "en"), "");
});

test("successful Apply outcomes stay successful and known audit codes are localized", () => {
  for (const status of ["applied", "ok", "completed", "healthy"]) assert.equal(operationOutcomeTone(status), "ok");
  assert.equal(operationOutcomeTone("failed"), "danger");
  assert.equal(operationOutcomeTone("denied"), "danger");
  assert.equal(operationOutcomeTone("staged"), "info");
  assert.equal(operationOutcomeTone("future-status"), "muted");
  const translate = (key) => `translated:${key}`;
  assert.equal(operationLabel("draft.save", translate), "translated:Сохранение черновика");
  assert.equal(operationLabel("routeros.import", translate), "translated:Импорт конфигурации RouterOS");
  assert.equal(operationLabel("auth.bootstrap", translate), "translated:Создание пароля панели");
  assert.equal(operationLabel("recovery.create", translate), "translated:Создание резервной копии");
  assert.equal(operationLabel("local_clients.create", translate), "translated:Добавлен объект конфигурации");
  assert.equal(operationLabel("policies.update", translate), "translated:Настройки объекта изменены");
  assert.equal(operationLabel("tls.import", translate), "translated:Импорт TLS-профиля");
  assert.equal(operationLabel("constructor", translate), "constructor");
  assert.equal(operationLabel("wan-direct", translate), "translated:Напрямую через WAN");
  assert.equal(operationLabel("future.action", translate), "future.action");
});

test("project directory prefill handles SSD and CHR roots without accepting traversal", () => {
  assert.equal(projectRootFromContainer("/usb1/xroute/root-1.7.2"), "usb1/xroute");
  assert.equal(projectRootFromContainer("xroute/root-1.7.2-amd64"), "xroute");
  assert.equal(projectRootFromContainer("pcie1/sb-gateway/root"), "pcie1/sb-gateway");
  for (const root of ["usb1/xroute/other", "usb1/../root-1.7.2", "flash/xroute/root", "root", "usb1//root", undefined]) assert.equal(projectRootFromContainer(root), "");
});
