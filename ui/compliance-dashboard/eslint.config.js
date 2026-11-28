import { registerHooks } from 'node:module';
import { defineConfig } from 'eslint/config';
import eslint from '@eslint/js';
import globals from 'globals';

// typescript-eslint v8 requires TypeScript's JS AST API (<6.1), while the
// project typechecks and builds with Go-native TypeScript 7 (tsc).
registerHooks({
  resolve(specifier, context, nextResolve) {
    if (specifier === 'typescript' || specifier.startsWith('typescript/')) {
      return nextResolve(
        `typescript-eslint-ts${specifier.slice('typescript'.length)}`,
        context
      );
    }
    return nextResolve(specifier, context);
  },
});

const { default: tseslint } = await import('typescript-eslint');

export default defineConfig(
  eslint.configs.recommended,
  tseslint.configs.recommended,
  {
    languageOptions: {
      globals: {
        ...globals.browser,
      },
    },
  },
  {
    rules: {
      '@typescript-eslint/no-unused-vars': ['error', { argsIgnorePattern: '^_' }],
      '@typescript-eslint/explicit-function-return-type': 'warn',
      'prefer-const': 'error',
    },
  },
  {
    ignores: ['dist/**', 'node_modules/**'],
  }
);
