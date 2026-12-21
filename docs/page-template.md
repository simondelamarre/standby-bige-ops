# Page template

`page.template` names an HTML file, next to the configuration, that replaces the
built-in waiting page. It is a Go [`html/template`](https://pkg.go.dev/html/template):
every `{{.Value}}` is escaped for where it appears (text, attribute, CSS,
JavaScript), so a value can never inject markup.

The smallest template that works:

```html
<!doctype html>
<html lang="{{.Lang}}">
<head>
<meta charset="utf-8">
<title>{{.Title}}</title>
{{.Runtime}}
</head>
<body>
  <h1>{{.Title}}</h1>
  <progress data-standby="progress" max="100"></progress>
  <p data-standby="status"></p>
</body>
</html>
```

`{{.Runtime}}` is required. It links the built-in stylesheet (your own `<style>`
comes after it and wins) and the script that asks for the wake, polls the status
and reloads the page once the app is back. Without it a visit wakes nothing.

## Values

| Value | Content |
|---|---|
| `.Lang` | `fr` or `en` |
| `.Title`, `.Message` | `page.title` and `page.message`, or the default texts personalised with `app_name` |
| `.AppName` | `page.app_name` |
| `.Reason` | Why the app sleeps; empty when `show_reason` is false |
| `.Contact` | `page.contact` (`https://` or `mailto:`), may be empty |
| `.LogoURL` | `/_standby/logo`, empty without a logo |
| `.Colors.Primary`, `.Colors.Background`, `.Colors.Text` | The three page colours, `#rrggbb` |
| `.Setup` | Lines describing the schedule and idle rule, with `show_setup` |
| `.ShowETA` | `page.show_eta` |
| `.Button`, `.Token` | The Start button is enabled; the token its form posts to `/_standby/wake` |
| `.Phase` | Phase when the page was served: `asleep`, `waking`, `sleeping`, `partial`, `failed`, `updating` (a deploy replaces the app) |
| `.T.*` | Built-in texts in the page language: `.T.Starting`, `.T.Button`, `.T.Contact`, `.T.SetupTitle`… |

## Hooks

The script fills the elements it finds, by attribute first, then by the
built-in ids:

| Attribute | Built-in id | Filled with |
|---|---|---|
| `data-standby="progress"` | `bar` | A `<progress>` gets its value (0 to 100); any other element its `width` in % |
| `data-standby="status"` | `status` | What is happening, in the page language |
| `data-standby="eta"` | `eta` | Time left, when `show_eta` is on |
| `data-standby="wake"` | `wake-btn` | The Start button, disabled when a wake cannot start |

For any other design, without a single hook:

- `html[data-standby-phase]` is `asleep`, `waking`, `sleeping`, `partial`,
  `failed`, `updating`, `awake`, then `ready` once the app answers;
- `var(--standby-progress)` goes from 0 to 1 on `<html>`;
- `standby:update` is dispatched on `document` at every status, with
  `detail = {phase, step, steps, canWake, etaSeconds, label, sleepInSeconds}`;
- `standby:progress` is dispatched when the bar moves, with
  `detail = {progress, eta}`.

```html
<script>
  document.addEventListener("standby:update", function (e) {
    document.querySelector("#step").textContent = e.detail.step + " / " + e.detail.steps;
  });
</script>
```

## Limits

- 256 KiB at most; the logo stays the only separate file.
- Nothing loads from another origin: no CDN, no web font service, no tracker.
  Inline your CSS and JavaScript, and use `data:` URIs for images and fonts.
- A template that does not parse, does not print `{{.Runtime}}` or names a value
  that does not exist is refused by `standby validate` and at start, before it
  replaces a running page. If it ever fails to render, visitors get the built-in
  page.

## Design it

```bash
standby preview --config examples/template/config.json
```

The preview simulates a wake-up without any machine and reads the template again
at every reload.
