import { createElement, type ComponentProps } from "react";
import { MdImage, isSafeMarkdownUrl } from "./MdImage";

function MdLink({ href, children }: ComponentProps<"a">) {
  if (!href || !isSafeMarkdownUrl(href)) return createElement("span", null, children);
  return createElement("a", { href, target: "_blank", rel: "noopener noreferrer" }, children);
}

// Stable object — never recreated
export const MD_COMPONENTS = { a: MdLink, img: MdImage };
