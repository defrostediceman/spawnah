/**
 * Conventional-commit rules for spawnah. Drives PR validation and semantic
 * versioning: feat -> minor, fix/perf/refactor/revert -> patch, `!`/BREAKING
 * CHANGE -> major.
 */
export default {
  extends: ['@commitlint/config-conventional'],
  rules: {
    'type-enum': [2, 'always', [
      'feat',     // New feature (minor)
      'fix',      // Bug fix (patch)
      'docs',     // Documentation only
      'style',    // Formatting, no code change
      'refactor', // Neither fixes a bug nor adds a feature (patch)
      'perf',     // Performance improvement (patch)
      'test',     // Adding or updating tests
      'build',    // Build system or external dependencies
      'ci',       // CI configuration
      'chore',    // Other changes that don't modify src or test files
      'revert',   // Reverts a previous commit (patch)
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
