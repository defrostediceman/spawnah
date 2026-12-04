/**
 * Conventional-commit rules for spawnah, checked on every PR.
 */
export default {
  extends: ['@commitlint/config-conventional'],
  rules: {
    'type-enum': [2, 'always', [
      'feat',     // New feature
      'fix',      // Bug fix
      'docs',     // Documentation only
      'style',    // Formatting, no code change
      'refactor', // Neither fixes a bug nor adds a feature
      'perf',     // Performance improvement
      'test',     // Adding or updating tests
      'build',    // Build system or external dependencies
      'ci',       // CI configuration
      'chore',    // Other changes that don't modify src or test files
      'revert',   // Reverts a previous commit
    ]],
    'type-case': [2, 'always', 'lower-case'],
    'type-empty': [2, 'never'],
    'subject-empty': [2, 'never'],
    'subject-full-stop': [2, 'never', '.'],
    // Subject case is intentionally not enforced: this is an acronym-heavy domain
    // (VM, TPM, DHCP, NAT, TOML, OCI) and commitlint has
    // no "allow acronyms" option, so the strict lower-case/sentence-case rule just
    // rejects legitimate subjects. The structural rules above still apply.
    'subject-case': [0],
    'header-max-length': [2, 'always', 100],
    'body-max-line-length': [2, 'always', 200],
    'footer-max-line-length': [2, 'always', 200],
  },
};
