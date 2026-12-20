import cards from "./share-cards.json";

type CardKey = keyof typeof cards;

export function shareCardMeta(key: string, url: URL) {
  const card = Object.prototype.hasOwnProperty.call(cards, key)
    ? cards[key as CardKey]
    : cards.docs;
  const origin =
    url.protocol === "https:" && url.hostname.endsWith(".kaptanto.pages.dev")
      ? url.origin
      : "https://kaptan.to";
  const image = origin + card.path;
  return [
    { property: "og:image", content: image },
    { property: "og:image:width", content: "1200" },
    { property: "og:image:height", content: "630" },
    { property: "og:image:type", content: "image/png" },
    { property: "og:image:alt", content: card.alt },
    { name: "twitter:card", content: "summary_large_image" },
    { name: "twitter:image", content: image },
    { name: "twitter:image:alt", content: card.alt },
  ];
}
