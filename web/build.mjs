// Build the dashboard into dist/: static files are copied as they are, the
// two font files are taken from their npm packages, and Tailwind compiles
// src/input.css into dist/app.css.
import { execFileSync } from "node:child_process";
import { cpSync, mkdirSync, rmSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(fileURLToPath(import.meta.url));
const src = join(root, "src");
const dist = join(root, "dist");

rmSync(dist, { recursive: true, force: true });
mkdirSync(join(dist, "fonts"), { recursive: true });

for (const file of ["index.html", "app.js", "favicon.svg"]) {
  cpSync(join(src, file), join(dist, file));
}

const fonts = [
  ["atkinson-hyperlegible-next", "atkinson-hyperlegible-next-latin-wght-normal.woff2"],
  ["atkinson-hyperlegible-mono", "atkinson-hyperlegible-mono-latin-wght-normal.woff2"],
];
for (const [pkg, file] of fonts) {
  const base = join(root, "node_modules", "@fontsource-variable", pkg);
  cpSync(join(base, "files", file), join(dist, "fonts", file));
  cpSync(join(base, "LICENSE"), join(dist, "fonts", `${pkg}.LICENSE.txt`));
}

const tailwind = join(root, "node_modules", ".bin", process.platform === "win32" ? "tailwindcss.cmd" : "tailwindcss");
execFileSync(tailwind, ["-i", join(src, "input.css"), "-o", join(dist, "app.css"), "--minify"], {
  cwd: root,
  stdio: "inherit",
  shell: process.platform === "win32",
});
console.log("built", dist);
