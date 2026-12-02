import React from "../../../sdk/ui/node_modules/react/index.js";
import { createRoot } from "../../../sdk/ui/node_modules/react-dom/client.js";
import { ContentGrid } from "../../../sdk/ui/dist/index.js";
import { ContentKitProvider } from "../../../sdk/ui/dist/react/provider.js";
import { createContentKitClient } from "../../../sdk/ui/dist/client.js";
import "../../../sdk/ui/dist/styles.css";
const root = createRoot(document.querySelector("#root"));
const client = createContentKitClient({ baseUrl: "/content" });
// The shipped grid as a host mounts it: badges, the lock rule, the layout and
// entity names are the host's props, never inferred from its kind or tier names.
window.cardLayout = {
  mount({ key, kind, surface, badge, compactVideo, hideLockTier, upperNames }) {
    const grid = {
      query: { kind }, surface, compactVideo, entityKinds: ["tag"],
      decorate: badge ? () => React.createElement("span", { "data-host-badge": "" }, "HD") : undefined,
      showLockBadge: hideLockTier ? (card) => !(card.access.tiers ?? []).includes(hideLockTier) : undefined,
    };
    const entityName = upperNames ? (name) => name.toUpperCase() : undefined;
    root.render(React.createElement(ContentKitProvider, { key, client, entityName }, React.createElement(ContentGrid, grid)));
  },
};
