// Critical-action approval gate helpers shared by the approval card and the
// approval records page.

const REVIEWER_KEY = "sw.approvalReviewer";

export const CRITICAL_CATEGORY_LABELS: Record<string, string> = {
  exploitation: "Exploitation",
  credential_attack: "Credential attack",
  destructive_write: "Destructive / write action",
  scope_expansion: "Scope expansion",
  high_volume: "High-volume / load-heavy",
  data_exfiltration: "Data exfiltration",
  persistence: "Persistence / backdoor",
  lateral_privesc: "Lateral movement / privilege escalation",
  unapproved_tool: "Tool outside the pre-approved toolset",
};

export function criticalLabel(category?: string): string {
  if (!category) return "";
  return CRITICAL_CATEGORY_LABELS[category] ?? category;
}

export function storedReviewer(): string {
  if (typeof window === "undefined") return "";
  try {
    return window.localStorage.getItem(REVIEWER_KEY) ?? "";
  } catch {
    return "";
  }
}

export function storeReviewer(name: string) {
  try {
    window.localStorage.setItem(REVIEWER_KEY, name.trim());
  } catch {
    /* storage unavailable */
  }
}

// askReviewer returns the reviewer identity for a critical decision, or null if
// the user cancelled. The name is written permanently to the approval log.
export function askReviewer(action: "approve" | "deny"): { reviewer: string; note?: string } | null {
  const name = window.prompt(
    `Critical action: enter your name to ${action}. It is saved permanently in the approval records.`,
    storedReviewer(),
  );
  if (name === null || !name.trim()) return null;
  storeReviewer(name);
  return { reviewer: name.trim() };
}
