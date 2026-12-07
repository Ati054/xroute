import { readConsoleSource } from "./console-source.mjs";
import assert from "node:assert/strict";
import test from "node:test";
import { normalizeLocalizedSource } from "./source-localization.mjs";

const page = normalizeLocalizedSource(await readConsoleSource());
const start = page.indexOf('name="display_name"', page.indexOf("Добавить источник"));
const end = page.indexOf('                {!cdnTransportKind', start);
const form = page.slice(start, end);

test("one source editor accepts subscription URLs, server links, and files", () => {
  assert.ok(start > 0 && end > start);
  for (const label of ["Ссылка подписки или сервера", "Из файла", "Проверять каждые", "Подписка включена", "Пути обновления", "WAN → VPN"]) {
    assert.ok(form.includes(label), label);
  }
  for (const name of ["display_name", "url", "refresh_value", "refresh_unit", "enabled"]) {
    assert.ok(form.includes(`name="${name}"`), name);
  }
  for (const handler of ["setRefreshViaDirect", "setRefreshViaVpn", "setSubscriptionUrl"]) {
    assert.ok(form.includes(handler), handler);
  }
  assert.match(form, /type=\{importServer \? "password" : "text"\}/);
  assert.match(form, /\{!importServer && <>/);
  assert.match(form, /discoveryMessage \? \(/);
  assert.match(form, /role="status">Загрузка ссылки/);
});

test("subscription toggle follows metadata and update modes preserve existing settings", () => {
  assert.ok(form.indexOf('label={tr(importServer ? "Сервер включён" : "Подписка включена")}') > form.indexOf("Данные подписки"));
  assert.match(form, /id: "wan", label: "WAN", direct: true, vpn: false/);
  assert.match(form, /id: "wan-vpn", label: "WAN → VPN", direct: true, vpn: true/);
  assert.match(form, /id: "vpn", label: "VPN", direct: false, vpn: true/);
  assert.match(form, /type="radio"\s+name="refresh_route_mode"/);
  assert.match(form, /checked=\{refreshViaDirect === mode.direct && refreshViaVpn === mode.vpn\}/);
  assert.match(form, /setRefreshViaDirect\(mode.direct\);\s+setRefreshViaVpn\(mode.vpn\)/);
  assert.match(page, /refresh_via_direct: refreshViaDirect,\s+refresh_via_vpn: refreshViaVpn/);
  assert.doesNotMatch(form, /Рабочие каналы|Резервные VLESS/);
  assert.match(page, /refresh_via_active_outbounds: refreshViaActiveOutbounds,\s+refresh_via_independent_reserves: refreshViaIndependentReserves/);
  assert.doesNotMatch(form, /setRefreshViaActiveOutbounds\(false\)|setRefreshViaIndependentReserves\(false\)/);
});

test("the full-width link follows the name and precedes refresh settings", () => {
  assert.ok(form.indexOf('name="display_name"') < form.indexOf('name="url"'));
  assert.ok(form.indexOf('name="url"') < form.indexOf('name="refresh_value"'));
  assert.match(form, /<label className="field form-span">\s+\{tr\(importServer \? "Ссылка сервера"/);
  assert.doesNotMatch(form, /<details className="subscription-refresh/);
});

test("subscription editor removes redundant explanatory copy", () => {
  assert.doesNotMatch(form, /Понятное имя|Служебный идентификатор|Ссылка показывается полностью|Выключенную подписку нельзя|Запрос идёт без системного|Если прямой WAN выключен|Узлы, названия, эмодзи|Сначала панель безопасно/);
  assert.doesNotMatch(page, /URL виден только авторизованному администратору панели/);
});
