/** The one language rule every device-slot page follows. */
export type Lang = "zh" | "en";

/**
 * Picks the first language of the browser's preference list the pages speak.
 * A list with neither (or no list) reads English.
 */
export function pickLang(preferred: readonly string[] | undefined): Lang {
  for (const tag of preferred ?? []) {
    const primary = tag.toLowerCase().split("-")[0];
    if (primary === "zh" || primary === "en") return primary;
  }
  return "en";
}

export function browserLang(): Lang {
  return pickLang(typeof navigator === "undefined" ? undefined : navigator.languages);
}
