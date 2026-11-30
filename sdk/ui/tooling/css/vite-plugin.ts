import type { Plugin } from "vite"

import { isolateCss } from "./isolate.ts"

/**
 * Isolates the emitted stylesheet, dist/styles.css: hosts import it
 * (`@openrails/contentkit-ui/styles.css`) as a file the browser caches, never
 * a string inside the JavaScript.
 */
export function ckuiCssPlugin(): Plugin {
  return {
    name: "openrails-contentkit-ui-css",
    enforce: "post",
    async generateBundle(_options, bundle) {
      const stylesheet = Object.values(bundle).find(
        (item) => item.type === "asset" && item.fileName.endsWith(".css")
      )
      if (!stylesheet || stylesheet.type !== "asset") {
        throw new Error("contentkit-ui build did not emit a stylesheet")
      }
      stylesheet.source = await isolateCss(String(stylesheet.source))
    },
  }
}
