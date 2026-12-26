/** Props react-markdown passes to an image. */
interface IMdImageProps {
  src?: string | Blob;
  alt?: string;
}

export function isSafeMarkdownUrl(url: string) {
  return /^(https?:|mailto:)/i.test(url);
}

/**
 * A markdown image shown as a link: loading it would send its URL off this
 * machine without anyone asking.
 */
export function MdImage({ src, alt }: IMdImageProps) {
  const url = typeof src === "string" ? src : "";
  const label = alt ? `Image: ${alt}` : "Image";
  if (!url || !isSafeMarkdownUrl(url)) return <span>[{label}]</span>;
  return (
    <a href={url} target="_blank" rel="noopener noreferrer" className="break-all">
      [{label}] {url}
    </a>
  );
}
