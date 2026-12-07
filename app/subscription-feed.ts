type FeedNode = {
  subscription_id?: unknown;
  subscription_display_name?: unknown;
};

export type SubscriptionFeed<T> = {
  id: string;
  name: string;
  nodes: T[];
};

// The API already returns subscriptions and their nodes in provider order.
// Grouping must never sort the feed or derive a group from a display label.
export function subscriptionFeedGroups<T extends FeedNode>(nodes: readonly T[]): SubscriptionFeed<T>[] {
  const feeds = new Map<string, SubscriptionFeed<T>>();
  for (const node of nodes) {
    const id = typeof node.subscription_id === "string" && node.subscription_id
      ? node.subscription_id
      : "unknown";
    const name = typeof node.subscription_display_name === "string" && node.subscription_display_name
      ? node.subscription_display_name
      : id;
    const feed = feeds.get(id);
    if (feed) feed.nodes.push(node);
    else feeds.set(id, { id, name, nodes: [node] });
  }
  return [...feeds.values()];
}

type GroupNode = FeedNode & { enabled?: unknown; label?: unknown; location_key?: unknown; provider_groups?: unknown };

export type ImportedSubscriptionGroup = {
  id: string;
  name: string;
  subscription: string;
  mode: "selector" | "urltest";
  preferred: string;
  members: { key: string; label: string }[];
};

export function importedSubscriptionGroups(nodes: readonly GroupNode[]): ImportedSubscriptionGroup[] {
  const groups = new Map<string, ImportedSubscriptionGroup>();
  const memberKeys = new Map<string, Set<string>>();
  for (const node of nodes) {
    const key = typeof node.location_key === "string" ? node.location_key : "";
    if (node.enabled === false || !key || !Array.isArray(node.provider_groups)) continue;
    for (const item of node.provider_groups) {
      if (!item || typeof item !== "object") continue;
      const { id, name, mode, preferred } = item;
      if (typeof id !== "string" || typeof name !== "string" || (mode !== "selector" && mode !== "urltest")) continue;
      const group: ImportedSubscriptionGroup = groups.get(id) ?? { id, name, mode, subscription: String(node.subscription_display_name ?? ""), preferred: "", members: [] };
      const seen = memberKeys.get(id) ?? new Set<string>();
      if (!seen.has(key)) {
        group.members.push({ key, label: typeof node.label === "string" ? node.label : key });
        seen.add(key);
        memberKeys.set(id, seen);
      }
      if (preferred === true) group.preferred = key;
      groups.set(id, group);
    }
  }
  return [...groups.values()];
}
