// Shared ReactMarkdown element overrides — module-level so it is stable across renders.

import { MdImage } from "./MdImage";

// Stable object — never recreated
export const MD_COMPONENTS = { img: MdImage };
