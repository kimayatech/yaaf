// Copies the logo files the site serves from ../brand, the only place they are edited.
import { copyFileSync, mkdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const site = join(dirname(fileURLToPath(import.meta.url)), "..");
const brand = join(site, "..", "brand");
const out = join(site, "public", "brand");
mkdirSync(out, { recursive: true });
for (const file of ["icon.svg", "icon-180.png", "logo-light.svg", "logo-dark.svg", "social-card.png"]) {
  copyFileSync(join(brand, file), join(out, file));
}
