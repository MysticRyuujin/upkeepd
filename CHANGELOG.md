# Changelog

Each release tag publishes its section below as the GitHub release notes. A
tag without a section fails the release before the image is built.

## Unreleased

## v0.1.3

### Changed

- The app now says "task" everywhere. It said both "chore" and "task" for the
  same thing. The item in Google Tasks is always called a "Google Task".
- A new calendar feed is named "Household tasks" by default. An existing feed
  keeps its name.

## v0.1.2

### Added

- Moving a Google Task to another day reschedules its task, the same as moving
  its calendar event. The task keeps its time of day, because a Google Task
  has only a date. A Google Task that Upkeepd wrote and nobody changed is
  never read as a move.

### Fixed

- The Done, Snooze and Skip buttons on the Agenda did nothing. The row's focus
  ring covered them and took every click.

### Security

- Built with Go 1.27.5, for GO-2026-7037 and GO-2026-7038 in `net/http` and
  `encoding/json`.

## v0.1.1

### Changed

- A completed task keeps its Google Calendar event, with a check mark in the
  title and the Graphite (grey) color.
- A task ticked off in Google Tasks marks its calendar event on the same sync,
  not the next one.

## v0.1.0

First release.
