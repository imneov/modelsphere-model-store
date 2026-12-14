import { readFile, writeFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { dirname, resolve } from "node:path";
import { compile } from "tailwindcss";

const require = createRequire(import.meta.url);
const presetId = "@modelsphere/ui/tailwind-preset";
const preset = require(presetId);
const frontend = new URL("../../deploy/helm/model-store/frontend/", import.meta.url);
const candidates = JSON.parse(await readFile(new URL("candidates.json", frontend), "utf8"));

const compiler = await compile(`
  @reference "tailwindcss/theme.css";
  @reference "@modelsphere/ui/base.css";
  @config "${presetId}";
  /* Namespace plugin utilities without altering host theme variables. */
  @custom-variant mstore (&);
  @layer utilities { @tailwind utilities; }
`, {
  async loadStylesheet(id, base) {
    const path = id.startsWith(".") ? resolve(base, id) : require.resolve(id, { paths: [base] });
    return { path, base: dirname(path), content: await readFile(path, "utf8") };
  },
  async loadModule(id) {
    const path = require.resolve(id);
    return { path, base: dirname(path), module: { presets: [{ ...preset, plugins: [] }] } };
  },
});

const css = compiler.build(candidates.filter((candidate) => candidate.startsWith("mstore:")));
const extraCss = await readFile(new URL("../src/styles.css", import.meta.url), "utf8");
await writeFile(new URL("model-files.css", frontend), `${css}\n${extraCss}`);
