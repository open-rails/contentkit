import { createContext, useContext, useMemo } from "react";
import { createTranslator, defaultMessages, type ContentKitUiMessageBundle, type Translator } from "./messages.js";

export const MessagesContext = createContext<Translator>(createTranslator(defaultMessages));

/**
 * The UI's translator; English defaults outside a `ContentKitUiProvider`.
 * words (a module constant) adds the admin namespaces a module shows as
 * English defaults under the provider's messages.
 */
export function useMessages(words?: ContentKitUiMessageBundle): Translator {
  const m = useContext(MessagesContext);
  return words ? m.with(words) : m;
}

/** A language's name in the UI's language ("ja" → "Japanese"). */
export function useLanguageName(): (code: string) => string {
  const { language } = useMessages();
  return useMemo(() => {
    let names: Intl.DisplayNames | undefined;
    try {
      names = new Intl.DisplayNames(language ? [language] : undefined, { type: "language" });
    } catch {
      names = undefined;
    }
    return (code: string) => {
      try {
        return names?.of(code) ?? code;
      } catch {
        return code;
      }
    };
  }, [language]);
}
