import { formatLocalizedText, localizedText } from "./i18n-text.ts";
import type { Locale } from "./locales";

const reasons = new Map([
  ["invalid_scheme", "URL подписки должен начинаться с https://."],
  ["dns_failed", "Не удалось определить адрес сервера подписки. Проверьте URL и DNS."],
  ["unavailable", "Сервер подписки не ответил. Проверьте URL и повторите попытку."],
  ["upstream_http_error", "Сервер подписки отклонил запрос. Проверьте, что ссылка активна."],
  ["non_public_destination", "Ссылка ведёт на локальный или служебный адрес; разрешены только публичные HTTPS-адреса."],
  ["too_large", "Подписка превышает безопасный размер."],
  ["too_many_redirects", "Ссылка подписки содержит слишком много перенаправлений."],
  ["unsupported_nodes", "В подписке нет поддерживаемых узлов."],
  ["unsupported_transport", "В подписке найден вариант транспорта, который пока не поддерживается."],
  ["invalid_node", "Один из узлов подписки содержит неполные или неверные параметры."],
  ["too_many_nodes", "В подписке слишком много узлов для безопасной загрузки."],
  ["invalid_content", "Формат подписки не распознан или один из узлов повреждён."],
  ["invalid_limit", "Проверьте ограничение числа узлов подписки."],
  ["no_refresh_channel", "Выберите канал для обновления подписки."],
  ["invalid_xray_outbound", "Xray отклонил настройки исходящего подключения."],
  ["invalid_xray_reality", "Недопустимый открытый ключ REALITY или shortId."],
  ["admission_cancelled", "Обновление подписки отменено."],
  ["source_changed", "Настройки подписки изменились во время ожидания. Повторите обновление для текущего источника."],
  ["busy", "Другая операция ещё выполняется. Дождитесь её завершения и повторите."],
  ["storage_full", "Недостаточно места для обновления подписки. Прежний каталог сохранён."],
  ["state_commit", "Не удалось сохранить каталог подписки."],
]);

export function subscriptionErrorReason(code: unknown): string | undefined {
  if (typeof code !== "string") return;
  if (/^upstream_http_[1-5][0-9]{2}$/.test(code)) return reasons.get("upstream_http_error");
  return reasons.get(code);
}

export function subscriptionAuditDetail(event: Record<string, unknown>, locale: Locale): string {
  if (event.action !== "subscriptions.refresh" || !event.details || typeof event.details !== "object") return "";
  const details = event.details as Record<string, unknown>;
  const code = details.error_code ?? details.error_type;
  const reason = subscriptionErrorReason(code);
  const parts: string[] = [];
  if (reason) parts.push(`${localizedText(reason, locale)} (${code})`);
  const count = details.nodes;
  if (typeof count === "number" && Number.isSafeInteger(count) && count >= 0) {
    parts.push(formatLocalizedText("Импортировано узлов: {count}", locale, { count }));
  }
  const skipped = subscriptionSkipDetail(details, locale);
  if (skipped) parts.push(skipped);
  return parts.join(" · ");
}

export function subscriptionSkipDetail(details: Record<string, unknown> | undefined, locale: Locale): string {
  if (!details) return "";
  const parts: string[] = [];
  const add = (count: unknown, label: string) => {
    if (typeof count === "number" && Number.isSafeInteger(count) && count > 0) {
      parts.push(formatLocalizedText(label, locale, { count }));
    }
  };
  add(details.skipped_nodes, "Пропущено узлов: {count}");
  const reasons = details.skip_reasons && typeof details.skip_reasons === "object"
    ? details.skip_reasons as Record<string, unknown> : {};
  const beforeReality = parts.length;
  add(reasons.reality_key, "Неверный ключ REALITY: {count}");
  add(reasons.reality_short_id, "Неверный shortId REALITY: {count}");
  if (parts.length === beforeReality) add(details.invalid_xray_reality, "С ошибками REALITY: {count}");
  add(reasons.unsupported_transport, "Неподдерживаемый транспорт: {count}");
  add(reasons.outbound_dependency, "Требуется другой прокси-узел: {count}");
  return parts.join(" · ");
}
