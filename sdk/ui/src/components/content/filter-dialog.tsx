import { lazy, Suspense, useState } from "react";
import type { ContentFilterDialogProps } from "./filter-dialog-panel.js";

export type { ContentFilterDialogProps } from "./filter-dialog-panel.js";

// The modal dialog and switch controls load on first open, not with every content grid.
const Panel = lazy(() => import("./filter-dialog-panel.js").then((m) => ({ default: m.ContentFilterDialogPanel })));

/** The same filter controls as ReaderSettings, without another language picker. Loads on first open. */
export function ContentFilterDialog(props: ContentFilterDialogProps) {
  const [opened, setOpened] = useState(props.open);
  if (props.open && !opened) setOpened(true);
  if (!opened) return null;
  return (
    <Suspense fallback={null}>
      <Panel {...props} />
    </Suspense>
  );
}
