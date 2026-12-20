import { cloudflarePagesAdapter } from "@builder.io/qwik-city/adapters/cloudflare-pages/vite";
import { extendConfig } from "@builder.io/qwik-city/vite";
import baseConfig from "../../vite.config";

const previewUrl = process.env.CF_PAGES_URL ?? "";
const prerenderOrigin =
  process.env.CF_PAGES_BRANCH !== "main" &&
  /^https:\/\/[a-z0-9-]+\.kaptanto\.pages\.dev$/.test(previewUrl)
    ? previewUrl
    : "https://kaptan.to";

export default extendConfig(baseConfig, () => {
  return {
    build: {
      ssr: true,
      rollupOptions: {
        input: ["src/entry.cloudflare-pages.tsx", "@qwik-city-plan"],
      },
    },
    plugins: [
      cloudflarePagesAdapter({
        // Keep public/sitemap.xml and let the Worker handle legacy query links at /.
        ssg: {
          include: ["/docs/*"],
          exclude: ["/"],
          origin: prerenderOrigin,
          sitemapOutFile: null,
        },
      }),
    ],
  };
});
