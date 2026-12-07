const separators = /[,|，、،]/u;
const leadingWhitespace = /^\p{White_Space}+/u;

type NameTerm = { text: string; exact: boolean };
type FilterError = "size" | "control" | "unclosed" | "empty" | "separator";

export function normalizeFilterName(value: string): string {
  return Array.from(value.replace(/[\uFE0E\uFE0F]/gu, "").replace(/^\p{White_Space}+|\p{White_Space}+$/gu, ""), (ch) =>
    ch === "İ" ? "i" : ch.toLowerCase(),
  ).join("").normalize("NFC");
}

export function parseNodeNameFilter(value: string): { terms: NameTerm[]; error?: FilterError } {
  if ([...value].length > 512) return { terms: [], error: "size" };
  if (/\p{Cc}/u.test(value)) return { terms: [], error: "control" };
  const terms: NameTerm[] = [];
  let rest = value.replace(leadingWhitespace, "");
  while (rest) {
    if (separators.test(rest[0])) {
      rest = rest.slice(1).replace(leadingWhitespace, "");
      continue;
    }
    if (rest[0] !== '"') {
      const end = rest.search(separators);
      const text = normalizeFilterName(end < 0 ? rest : rest.slice(0, end));
      if (text) terms.push({ text, exact: false });
      rest = end < 0 ? "" : rest.slice(end);
      continue;
    }
    const quoted = /^"((?:""|[^"])*)"/u.exec(rest);
    if (!quoted || rest[quoted[0].length] === '"') return { terms: [], error: "unclosed" };
    const text = normalizeFilterName(quoted[1].replace(/""/gu, '"'));
    if (!text) return { terms: [], error: "empty" };
    rest = rest.slice(quoted[0].length).replace(leadingWhitespace, "");
    if (rest && !separators.test(rest[0])) return { terms: [], error: "separator" };
    terms.push({ text, exact: true });
  }
  return { terms };
}

export function matchesFilterName(label: string, terms: NameTerm[], empty: boolean): boolean {
  return terms.length ? terms.some(({ text, exact }) => exact ? text === label : label.includes(text)) : empty;
}

export const nameFilterErrors = {
  size: "Сократите список до 512 символов.",
  control: "Удалите управляющие символы.",
  unclosed: "Закройте двойные кавычки вокруг полного имени.",
  empty: "Укажите имя внутри кавычек.",
  separator: "Разделите условия запятой или |.",
} as const;
