import { useContext, type ComponentProps } from "react";
import { isSameOriginUrl, safeUrl } from "../../client/safe-url.js";
import { ContentKitContext } from "../../react/context.js";

/** A plain link followed in-app through the provider's navigate, when the host gives one. */
export function InAppLink({ href, onClick, ...props }: ComponentProps<"a"> & { href: string }) {
  const navigate = useContext(ContentKitContext)?.navigate;
  const safe = safeUrl(href);
  return (
    <a
      {...props}
      href={safe}
      onClick={(e) => {
        onClick?.(e);
        if (
          !navigate ||
          !safe ||
          props.target ||
          props.download !== undefined ||
          !isSameOriginUrl(safe) ||
          e.defaultPrevented ||
          e.button !== 0 ||
          e.metaKey ||
          e.ctrlKey ||
          e.shiftKey ||
          e.altKey
        ) return;
        e.preventDefault();
        navigate(safe);
      }}
    />
  );
}
