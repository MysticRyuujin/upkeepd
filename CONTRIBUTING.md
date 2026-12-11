# Contributing

Thanks for helping with Upkeepd. It is a personal project, so reviews happen
when the maintainer has time.

## Before you start

- Report a security issue privately, as [SECURITY.md](SECURITY.md) explains.
  Do not open a public issue for it.
- For a bug, open an issue with the steps to reproduce it.
- For a new feature or a large change, open an issue first. Agree on the
  approach before you write the code.

## Make the change

1. Fork the repository and make a branch from `main`.
2. Follow the conventions in [AGENTS.md](AGENTS.md). They apply to people too.
   [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md) explains the local setup.
3. Add a regression test for a fix.
4. Run the checks:

   ```sh
   make lint
   make test
   make test-integration   # needs Docker; required for SQL changes
   ```

## Open a pull request

- Write a title that a user can understand. The title goes into the release
  notes.
- Fill in the pull request template, including the checks you ran.
- CI must pass. The maintainer labels and merges the pull request, as one
  squashed commit.

By contributing, you agree to license your work under the
[GNU Affero General Public License v3.0](LICENSE), the same as the project.

Everyone in the project follows the [code of conduct](CODE_OF_CONDUCT.md).
