import { defineConfig, mergeConfig } from "@coderabbitai/config"
import base from "./.coderabbit/base.yaml"

// CodeRabbit always reviews the default branch, and base_branches cannot remove it.
export default defineConfig((ctx) =>
  mergeConfig(
    base,
    ctx.pr?.baseBranch === "main" ? { reviews: { auto_review: { enabled: false } } } : {},
  ),
)
