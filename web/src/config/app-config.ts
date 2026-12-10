import { t } from "@/i18n";

import packageJson from "../../package.json";

const currentYear = new Date().getFullYear();

export const APP_CONFIG = {
  name: "ANVIL",
  version: packageJson.version,
  copyright: `© ${currentYear}, ANVIL.`,
  meta: {
    title: t("ANVIL — Autonomous Engineering Console"),
    description: t("Console for the self-hosted autonomous coding agent"),
  },
};
