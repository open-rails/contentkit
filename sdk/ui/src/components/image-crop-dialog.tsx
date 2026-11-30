import { lazy, Suspense, useState } from "react";
import type { ImageCropDialogProps } from "./image-crop-panel.js";

export type { ImageCropDialogProps } from "./image-crop-panel.js";

// The cropper (react-easy-crop) loads on first open, not with the page.
const Panel = lazy(() => import("./image-crop-panel.js").then((m) => ({ default: m.ImageCropPanel })));

/** Pan, zoom (slider, wheel, pinch, keyboard), rotate and confirm a fixed-aspect edit. The cropper loads when first opened. */
export function ImageCropDialog(p: ImageCropDialogProps) {
  const [opened, setOpened] = useState(p.open);
  if (p.open && !opened) setOpened(true);
  if (!opened) return null;
  return (
    <Suspense fallback={null}>
      <Panel {...p} />
    </Suspense>
  );
}
