import { createElement, type ComponentProps } from "react";
import { MdImage } from "./MdImage";
import { isSafeMarkdownUrl } from "./isSafeMarkdownUrl";

/** Renders a markdown link only when its URL uses an allowed scheme. */
function MdLink({ href, children }: ComponentProps<"a">) {
  if (!href || !isSafeMarkdownUrl(href)) return createElement("span", null, children);
  return createElement("a", { href, target: "_blank", rel: "noopener noreferrer" }, children);
}

// Stable object — never recreated
export const MD_COMPONENTS = { a: MdLink, img: MdImage };
