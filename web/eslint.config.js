import js from "@eslint/js";
import globals from "globals";
import reactHooks from "eslint-plugin-react-hooks";
import reactRefresh from "eslint-plugin-react-refresh";
import tseslint from "typescript-eslint";

export default tseslint.config(
  { ignores: ["dist", "../internal/web/static"] },
  {
    files: ["src/**/*.{ts,tsx}"],
    extends: [
      js.configs.recommended,
      // Type-aware rules: the interesting bugs here are floating promises and
      // misused awaits, and neither is visible without the type checker.
      ...tseslint.configs.recommendedTypeChecked,
    ],
    languageOptions: {
      ecmaVersion: 2022,
      globals: globals.browser,
      parserOptions: {
        project: ["./tsconfig.json"],
        tsconfigRootDir: import.meta.dirname,
      },
    },
    plugins: {
      "react-hooks": reactHooks,
      "react-refresh": reactRefresh,
    },
    rules: {
      ...reactHooks.configs.recommended.rules,
      "react-refresh/only-export-components": [
        "warn",
        { allowConstantExport: true },
      ],
      // React discards what an event handler returns, so an async onClick is
      // the ordinary way to write one. The rule still guards the cases where
      // a dropped promise is a bug.
      "@typescript-eslint/no-misused-promises": [
        "error",
        { checksVoidReturn: { attributes: false } },
      ],
      // Every panel loads its data in an effect on mount. Moving that to a
      // suspense boundary or a data layer is a change worth making on its own,
      // not a lint fix, so it warns rather than fails.
      "react-hooks/set-state-in-effect": "warn",
    },
  },
);
