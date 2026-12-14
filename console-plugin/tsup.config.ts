import { definePluginConfig } from "@modelsphere/plugin-sdk/build";

export default definePluginConfig({
  name: "model-files",
  entry: "src/runtime.tsx",
  chartDir: "../deploy/helm/model-store",
  outDir: "../deploy/helm/model-store/frontend",
  cssSource: "src",
  tsup: { clean: true },
});
