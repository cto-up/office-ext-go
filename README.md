# office-ext-go

Write the service of an Office extension in Go. The kit receives the key, checks
signatures, runs each event once, calls Office, and forgets an installation.

```bash
go get github.com/cto-up/office-ext-go
```

> Note: v0.x. A new ability is a new small interface; existing ones do not grow.

## Write a service

1. Copy [`examples/hello`](examples/hello): a manifest, a settings form, and a `main.go` of 50 lines.
   Check: `go test ./...` passes.
2. Change `id` and `prefix` in `extension.json`.
   Check: the service starts. A prefix that is not `<provider>_<name>` stops it.
3. Write the methods your manifest needs:

   | Interface | Methods | Needed when |
   | --- | --- | --- |
   | `Extension` | `Check`, `Configure`, `Erase` | Always |
   | `EventHandler` | `Event` | `service.events` names one |
   | `Commander` | `Commands` | `provides.commands` names one |
   | `Tester` | `Test` | You want **Send a test** |
   | `Connector` | `CheckConnection`, `Connect`, `Disconnect` | `"for": "person"` |
   | `Keeper` | `Removed`, `Usage` | `service.keeps`: you hold people's work |
   | `Worker` | `Work` | You act without being asked: a mailbox to watch |

   Check: the service starts. If one is missing it says so: `the manifest has events, and Event is missing`.

   > Note: with `"keeps": true` under `service`, a removal calls `Removed`, and `Erase` comes only when an administrator
   > asked for it, 7 days later. Without it, a removal calls `Erase` at once.

4. Return a `Problem` for what an administrator can correct, and any other error for the rest.
   Check: Office shows the message beside the field.

   ```go
   return officeext.Problem{Field: "password", Message: officeext.Text{"en": "Wrong password"}}
   ```

> Note: until the first `Configure` has returned, the key opens nothing in Office. Do not call Office from `Check` or `Configure`.

> Note: `Configure` gets all the settings, passwords included, and the kit keeps them: read them back in `in.Settings`.
> It also runs when the installation is about to move to another version of your manifest, newer or older: `in.Version` is that one.
> Return a `Problem` if you cannot work with it: the installation keeps its version and its settings, and Office asks again in an hour.
> Called for the version you have already, return nil.

> Note: never put a setting in an error: errors are logged.

## Call Office

| You want | Write |
| --- | --- |
| A card | `id, err := in.Office.CreateCard(ctx, officeext.Card{Title: "…", Board: teamID})` |
| To change it | `in.Office.UpdateCard(ctx, id, officeext.Card{Status: "DONE"})`: an empty field stays as it is |
| Its fields | `officeext.Card{Fields: officeext.Fields{"acme_mail_status": "new"}}`: `nil` empties one, the others stay |
| A card nobody owns | `OwnerID: officeext.Nobody`. Without an owner, a new card belongs to the extension |
| A file on it, up to 25 MB | `in.Office.AttachFile(ctx, id, "offer.pdf", data)` |
| Your app on it | `in.Office.State(ctx, id, "acme_mail_thread")` reads it; `in.Office.Apply(ctx, id, "acme_mail_thread", officeext.Put("m1", message))` writes in it, and puts it on the card the first time |
| Who wrote in your app | `Writers[id].Kind` of what `State` returns: do what only a person may ask when it is `officeext.WriterPerson`, and never when it is missing |
| Any other tool | `in.Office.Call(ctx, "office_get_item", args, &out)` |

A refusal is an `*OfficeError`; its `Code` is Office's, such as `rate_limited`.

> Note: a call is tried once. If the connection was lost, `CreateCard` may have made the card.

## Decide on a card's fields

For a verdict that must not outlive what it was given on.

1. In `extension.json`, name the fields under `provides.fields`: `"writer": "extension"` for the one only you write, and `"resets_with"` for those whose change empties it.
   Add `item.fields_changed` to `service.events`.
2. On that event, read the card, decide, and write with the values you decided on:

   ```go
   var card struct{ Fields officeext.Fields }
   if err := in.Office.Call(ctx, "office_get_item", map[string]string{"id": e.Data.ItemID}, &card); err != nil {
       return err
   }
   held := officeext.Fields{"acme_check_amount": card.Fields["acme_check_amount"]}
   err := in.Office.UpdateCardIf(ctx, e.Data.ItemID, held, officeext.Card{Fields: officeext.Fields{"acme_check_status": "within_limits"}})
   ```

   Check: with the fake Office, `card.Write(officeexttest.Person("ana"), fields)`, then `in.FieldsChanged(card, changed...)`.
3. Act on the refusals:

   | `errors.Is(err, …)` | Then |
   | --- | --- |
   | `officeext.ErrFieldsChanged` | The card has other values, 10 at most compared, and nothing was saved. Read it and decide again |
   | `officeext.ErrFieldReadOnly` | Another extension writes this field, or yours is off that board. Do not try again |

> Note: `e.Data.Fields` has the keys that changed, never a value. What you write yourself comes back in no event.

## Do what somebody asks

1. Name the command under `provides.commands` of `extension.json`, and give its function by the same key:

   ```go
   func (service) Commands() map[string]officeext.Command {
       return map[string]officeext.Command{"acme_check_approve": approve}
   }

   func approve(ctx context.Context, in officeext.Installation, run officeext.Run) (string, error) {
       err := run.AsPerson.UpdateCard(ctx, run.CardID, officeext.Card{Status: "DONE"})
       return "Approved.", err
   }
   ```

   Check: the service starts. It names a command that has no function. One that `opens` a page needs none: Office never sends it.
2. Use `run.AsPerson` for what they ask: Office applies their rights, and History names both of you. Use `in.Office` for your own work, and for a file over 3 MB.
3. Return the sentence they read, 1 to 300 characters, in `run.Locale`: `officeext.Text{"en": "Approved.", "fr": "Approuvé."}.In(run.Locale)`. Return a `Problem` for what they can correct: the kit picks its language.
   Check: `run := in.Run(officeexttest.Person("ana"), card, "acme_check_approve", nil)`, then `run.Status()` and `run.Sentence()`. After `office.Speaks("ana", "fr")`, Ana reads French.
4. When an AI agent needs more than the sentence, give it an object with `run.SetData`, 16 KiB at most. From one of your pages it is what `app.run` gives the page, 256 KiB at most, and `run.TeamID` is the team it is open for. Put the words of somebody else, such as the title of an email, under a key named `quoted`, and none in the sentence.
   Check: `run.Data()`.

| What happens | Then |
| --- | --- |
| Any other error, or a panic | They read a plain sentence, in their language, such as "It did not work. Look at the card before you ask again."; the error is in your log |
| Office tells you twice | Your function runs once. The run is recognised for 30 days |
| 15 minutes pass | `ctx` ends, `run.AsPerson` stops working, and Office says "No answer" |
| The run ended, or the extension was turned off | `run.AsPerson` answers `key_refused`: return that error. Nothing is tried again |
| Your service is asked to stop | The command has 20 seconds to end, then `ctx` ends and they read that the extension restarted |
| Your service is killed | They read "No answer" after 15 minutes. **The command is not begun again**: half of it may be done. They ask again if they want |

> Note: let `ctx` stop your function: the kit cannot.

> Note: never keep or log `run.Input`, unless you must: it is what a person typed. The kit does neither.

## Have your links show what they lead to

1. Name what you hold under `provides.things` of `extension.json`: its page, its path, and two commands with the effect `read`:

   ```json
   "things": [{ "key": "form", "label": { "en": "Form" }, "icon": "list_checks", "page": "forms", "path": "{id}",
                "describe": "acme_forms_describe", "find": "acme_forms_find" }]
   ```

   Check: `npx office-ext check`.
2. Answer both with `officeext.Things`, for the person who looks:

   ```go
   func things(ctx context.Context, in officeext.Installation, run officeext.Run, q officeext.ThingQuery) ([]officeext.Thing, error) {
       if len(q.IDs) > 0 {
           return formsByID(ctx, in.ID, q.IDs, q.Teams)
       }
       return formsByTitle(ctx, in.ID, q.Text, q.Teams)
   }

   // In Commands: "acme_forms_describe": officeext.Things(things), "acme_forms_find": officeext.Things(things)
   ```

   Check: `in.DescribeThings(person, teams, "form", "f1")` and `in.FindThings(person, teams, "form", "leave")`.
3. Leave out what is of no team of `q.Teams`, or what the person may not open: its link is then shown locked, with no title.

| Limit | |
| --- | --- |
| Time | 2 seconds. Office then shows a plain link, and the search says that you did not answer |
| An answer | 50 described, 20 found |
| A text | Title 200 characters, state 40, person 100. `Things` refuses more, and says so in your log |

> Note: Office keeps no answer, and who looked is written nowhere: do the same.

## Give a page its files, and tell it what is new

1. Give the command a field of files in `extension.json`: `"files": { "type": "array", "format": "file", "title": "Files" }`. Your page fills it with the ids of `app.pickFiles`.
2. Read each one while the run is open, and copy what you must keep:

   ```go
   var input struct{ Files []string }
   if err := json.Unmarshal(run.Input, &input); err != nil { return "", err }
   f, err := run.File(ctx, input.Files[0]) // f.Name, f.Data
   ```

   Check: `id := in.PickFile(person, "a.pdf", data)`, then `in.RunOnPage(person, team, key, map[string]any{"files": []string{id}})`.
3. To give one, leave it in Office and put it in the data. Your page saves it with `app.saveFile(id)`:

   ```go
   given, err := run.GiveFile(ctx, "invoice.pdf", data)
   if err != nil { return "", err }
   return "Here it is.", run.SetData(given)
   ```

   Check: `run.Given()`.
4. When something new came, say so with your own key. The open page asks again, and the menu shows the number:

   ```go
   err := in.Office.PageChanged(ctx, officeext.PageChange{Page: "inbox", Connection: c.ID, Count: &unread})
   ```

   Check: `in.PageChanges()`.

| Limit | |
| --- | --- |
| A file | 25 MB, and 10 given for a run. They have 15 minutes to save one |
| `PageChanged` | 30 a minute for one page of one team or connection. `Count` is 0 to 1,000,000; 0 clears it, nil leaves it |

## Give a page to people without an account

1. In `extension.json`, add to `service`: `"public": { "name": "forms" }`. Office then opens `/go/forms/<token>` on the
   organization's own address, and sends the browser to you.
2. Make a token nobody can guess for each page, up to 100 of `A-Z a-z 0-9 _ -`, and give people the link:

   ```go
   org, err := in.Office.Organization(ctx) // org.Name, org.Logo: show them first
   link := org.PublicAddress + token
   ```

3. Answer the visitors. `r.URL.Path` is `/<token>`, then what your page adds:

   ```go
   func (s *service) ServePublic(w http.ResponseWriter, r *http.Request, in officeext.Installation) {
       token, rest, _ := strings.Cut(r.URL.Path[1:], "/")
       form, err := s.form(r.Context(), in.ID, token) // of this installation only
   ```

   Check: `status, page := in.Visit("GET", token, nil)`.

> Note: the page has no origin: a form is sent and scripts run, but there is no cookie, no storage and no `fetch` to
> your service. Lead to your other pages with links relative to the page.

> Note: a removed installation's pages are closed for you. While it is turned off, Office closes the links; a page
> already open still reaches you.

> Note: `Organization` is a call to Office: keep its answer some minutes.

## Work for each person

With `"for": "person"`, each person connects an account of their own, and you work for them alone.

1. Write `Connector`. The kit keeps `c.Settings`, encrypted, after `Connect` returned nil.
   Check: `in.Connect(officeexttest.Person("ben"), settings)` in a test.
2. In a command, use `run.Connection.Setting("password")`: the account of who asked. `run.AsPerson` opens their private board.
   Check: `in.Run` for two people uses two accounts.
3. For what happens while they are away, list the accounts in `Work` with `all.Connections(ctx, in)`, and open a pass when there is something to do:

   ```go
   office, _, err := in.OpenPass(ctx, c.ID)
   if errors.Is(err, officeext.ErrConnectionOver) { return stop(c.ID) }
   _, err = office.CreateCard(ctx, officeext.Card{Title: "Answer Lea", Board: officeext.PrivateBoard})
   ```

   Check: the card's `Owner()` is the person, in a test.
4. Delete the rest of what you hold in `Disconnect`. Give your table `REFERENCES acme_mail_connections (installation_id, id) ON DELETE CASCADE`, and it goes by itself.
   Check: `account.Disconnect()` in a test, then your table is empty.

> Note: with `"who": true` on a command, `run.Person` has the name and email address of whoever asked; the guest of a meeting has no address. It stays out of prints and logs: keep it out of yours.

> Note: in a meeting without `run.TeamID`, and for a guest, `run.AsPerson` opens nothing: `ErrNoPass`.

> Note: an AI agent may ask for a person: `run.By.Kind` is `agent` and `run.AgentName` its name.

> Note: nobody may learn who connected or when: put no address, name or connection in a log. The kit does not.

## Have people sign in at a provider

For an account of Microsoft 365, Google, or any other with OAuth 2.0, in the form of an administrator or of a person.

1. Add the field to your settings form. `account` names the field with the address they must sign in as; leave it out when any account will do:

   ```json
   "mailbox": { "type": "oauth", "providers": ["microsoft", "google"], "account": "address", "title": "Mailbox" }
   ```

2. Say what you ask of each provider:

   ```go
   cfg.Providers, err = officeext.ProvidersFromEnv(map[string][]string{
       "microsoft": {"https://outlook.office.com/IMAP.AccessAsUser.All"},
       "google":    {"https://mail.google.com/"},
   })
   ```

   Check: without `MICROSOFT_CLIENT_ID`, `sign-in-state` does not name Microsoft, and Office does not offer it.
   For another provider, add your own `officeext.Provider`.
3. Register `<PUBLIC_URL>/oauth/callback` as the return address at the provider.
   Check: signing in from Office comes back to it.
4. Ask for a token each time you need one, and keep it nowhere:

   ```go
   token, err := in.Token(ctx, in.SignedIn("mailbox"))
   if errors.Is(err, officeext.ErrSignInAgain) { return waitForThem() }
   ```

   In `Check` and `Configure`, read the `SignedIn` from the settings you are given. For a person, `c.SignedIn("mailbox")`.
   Check: `provider := officeexttest.NewProvider(t, "microsoft", "support@acme.example")`, then `in.SignIn("mailbox", "microsoft", "support@acme.example")` in a test.
5. When the server you use the token at refuses it, ask for another with `in.RenewToken(ctx, signedIn, token)`: an access taken back is then known at once.
   Check: `provider.Revoke()` in a test, then `in.SignInState("").Again` names the field.

| What happens | Then |
| --- | --- |
| They sign in as another address than `account` | Refused, with both addresses |
| They do not accept, or not all | Refused, and nothing is kept |
| The provider gives a new refresh token | It is saved before the access token is given to you. Two readers at once renew once |
| The provider refuses to renew | `ErrSignInAgain`, and Office's page says **Sign in again** |
| The provider does not answer | Another error: try later |
| Nobody saves the form | The tokens are deleted after an hour |

> Note: the ticket Office gives works once, for 10 minutes, for the page of that Office only, and the provider's answer in the same browser only. A link sent to somebody else signs nobody in.

## Keep data of your own

1. Give your tables to `ConfigFromEnv`, in order. Names start with your prefix, and each row leads to its installation:

   ```go
   cfg, err := officeext.ConfigFromEnv(ctx, manifest,
       `CREATE TABLE acme_mail_threads (
          installation_id uuid NOT NULL REFERENCES acme_mail_installations (id) ON DELETE CASCADE,
          message_id text NOT NULL,
          PRIMARY KEY (installation_id, message_id))`)
   ```

   Check: the table exists after the service has started.
2. Use the kit's connections, so that you stay under your role's limit. In memory there are none:

   ```go
   if store, ok := cfg.Store.(*officeext.PostgresStore); ok { pool = store.Pool() }
   ```

3. For a change, add a statement at the end. Never edit one that has run.

> Note: with `ON DELETE CASCADE`, an erase takes your rows too, and a handler still at work cannot write one after it.

> Note: `<prefix>_installations`, `<prefix>_deliveries`, `<prefix>_connections`, `<prefix>_sign_ins` and `<prefix>_migrations` are the kit's.

## Test it

```go
func TestAnEventIsAnswered(t *testing.T) {
    office := officeexttest.New(t, service{}, "extension.json")
    in := office.Install(map[string]any{"password": "secret"})
    card := in.Card(officeext.Fields{"acme_mail_status": "new"})

    in.Event("item.done", map[string]any{"id": card.ID})

    if got := card.Field("acme_mail_status"); got != "answered" { t.Fatalf("status is %v", got) }
}
```

The fake Office is a real HTTP server. It sends setup, settings, updates, events and tests twice, so a service that acts twice fails here.

| Call | Then |
| --- | --- |
| `office.Down()`, `Up()` | Office answers 503. `d := in.Event(…)` has `d.Status` 500; `d.Again()` is Office's next try |
| `office.LoseAnswer("office_create_item")` | The next such call works, and its answer is lost |
| `card.Delete()` | A person deleted the card: `not_found` |
| `office.Late(time.Second)` | Office is slow |
| `office.Refuse("cards")` | Every card tool is refused |
| `office.Answer("office_list_boards", fn)` | Adds a tool the fake one does not have, or replaces one |
| `card.Panel(app).Write(officeexttest.Person("ana"), ops…)` | A person, or an `Agent`, writes in your app. `WrittenBy(officeexttest.Service)` is what you wrote. Schemas are not checked |
| `card.Write(officeexttest.Person("ana"), fields)` | A person, or an `Agent`, changes the card's fields, by the rules of `writer` and `resets_with`. It answers your keys that changed. The kind of a value is not checked |
| `in.FieldsChanged(card, changed...)` | Sends `item.fields_changed` |
| `in.Changed(card, "due_on", "title")` | Sends `item.changed`: somebody else changed the card |
| `run := in.Run(officeexttest.Person("ana"), card, key, input)` | A person asks for a command. The service is told twice, and `run` is over: `Status()`, `Sentence()`. `card.ChangedBy()` says who changed the card. `in.Start` does not wait; `run.Tell()` tells once more |
| `in.RunOnPage(officeexttest.Person("ana"), teamID, key, input)` | The same from one of your pages, open for a team: `""` with `"for": "person"` |
| `in.RunInMeeting(officeexttest.Guest("dan"), meetingID, teamID, key, input)` | The same from your panel in a meeting, by a `Person` or a `Guest`. `office.Knows("dan", "Dan", "")` names them for a command with `"who": true` |
| `office.RunsLast(time.Second)` | The next runs have less than 15 minutes |
| `office.Draft()` | Not installed yet: try `Check` and `Configure` with wrong settings |
| `in := office.InstallVersion("1.0.0", settings)`, then `in.Update("1.1.0", settings)` | An installation changes version. `officeexttest.Keep` stands for a password not typed again |
| `account := in.Connect(officeexttest.Person("ben"), settings)` | A person connects their account; `TryConnect` when you may refuse it, `CheckConnection` to test one. `account.Disconnect()`, `account.Card(fields)` on their private board |
| `provider := officeexttest.NewProvider(t, "google", address)`, with `officeexttest.WithProviders(provider.Config("mail"))` | A fake provider, where `address` signs in at once. `SignsInAs`, `Refuse`, `Grant`, `Revoke`, `Down`, `Up`, `TokensLast`; `AccountOf(token)` says whether a token works |
| `in.SignIn(field, "google", address)` | Somebody signs in: the value for `Configure` or `Connect`. `TrySignIn` when it may be refused; `in.SignInState("")` |
| `in.NewKey()`, `in.Off()`, `in.Erase()` | A new key, turned off, erased |
| `in.Remove()`, `in.Usage()`, `in.InstallAgain(settings)` | With `keeps`: removed, what you count, installed again with the same ID |
| `officeexttest.EraseOne(t, first, second, held)` | Erases the first and checks, with your count `held(in)`, that nothing of it is left and all of the second is. Every service that keeps data needs it |
| `officeexttest.WithStore(store)` | Runs on your Postgres |

## Run it

On your machine, in memory:

```bash
OFFICE_EXT_DEV=1 OFFICE_URL=https://acme-test.office.example go run .
```

Check: it logs `listening`. Everything is lost when it stops.

On a server:

1. Make a key, and keep a copy apart from the database: `openssl rand -hex 32`.
2. Set the variables below, and start the service behind an `https` address that leads to its root.
   Check: `GET /healthz` answers 200 and the `version` of your manifest.
3. On a server of your own, paste the **setup code** in `OFFICE_SETUP_CODE` and restart.
   Check: **Test connection** in Office says it works.
4. Give the container 30 seconds to stop: what is at work ends first.

| Variable | Holds | Without it |
| --- | --- | --- |
| `OFFICE_URL` | The Offices you work for, separated by commas: `https://acme.office.example`, or `https://*.office.example` for each of its organizations | Does not start |
| `DATABASE_URL` | Postgres, as your extension's role; tables go in the first schema of its search path. 4 connections, unless `pool_max_conns` says otherwise | Does not start |
| `OFFICE_EXT_TABLES_ONLY` | `1`: brings the tables up to date and ends. A deploy runs it with a role that may change tables; the service then needs only `SELECT`, `INSERT`, `UPDATE`, `DELETE` | Tables are made at the start |
| `ENCRYPTION_KEY` | 64 hexadecimal digits | Does not start |
| `PORT` | Where to listen | 8080 |
| `OFFICE_SETUP_CODE` | The code copied from Office. One already accepted changes nothing | Office sets the service up |
| `PUBLIC_URL` | The `https` address of this service, as browsers reach it, with nothing after the host. It is the address Office calls | Does not start with a provider. In development, `http://localhost:<port>` |
| `MICROSOFT_CLIENT_ID`, `MICROSOFT_CLIENT_SECRET` | Your application at Microsoft Entra | Microsoft is not offered |
| `MICROSOFT_TENANT` | The one directory whose accounts may sign in | A work account of any organization |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET` | Your OAuth client at Google | Google is not offered |
| `OFFICE_EXT_DEV` | `1`: memory and `http://localhost` are allowed, and only this machine can reach the service | Production |

> Note: a lost `ENCRYPTION_KEY` cannot be replaced: each installation must be set up and configured again, in an empty database.

## What is guaranteed

| | |
| --- | --- |
| Not from Office | The signature is checked on the raw body, before it is parsed. A wrong one, or a call over 5 minutes old, is 401 and nothing runs |
| An event sent twice | `Event` runs once, even if both arrive at the same moment, on two instances. It is recognised for 30 days |
| `Event` returns an error, or panics | Office is told to send it again: 5 more tries over 15 hours. `Event` runs again |
| `Event` is slow | After 12 seconds Office is told to try again, and `Event` goes on, for 4 minutes at most. The next try finds it done |
| The process dies in `Event` | The event is not lost. It runs again at the first try that comes 5 minutes after it began |
| An erase | Every row of the installation goes, yours too with `ON DELETE CASCADE` |
| Keys, secrets, settings and tokens | Encrypted with AES-GCM, and readable only in their own row |

**Not guaranteed:** that what `Event` *did* happened once. If it fails or dies halfway, what it had done is done again.
Make it safe to repeat: keep `e.Delivery` in your own table, in the same transaction as your change, or look before you create.

| Limit | |
| --- | --- |
| A body from Office | 64 KiB, then 413 |
| Settings | 16 KiB, then 413 |
| `Check`, `Configure`, `Test`, `Erase`, and those of `Connector` | 18 seconds, then their context ends |
| Sign-ins begun and not saved, for an installation | 50, then a `Problem` |
| Signing in · saving the form after | 10 minutes · 1 hour, then they sign in again |
| A ticket or a state · a code · a token | 200 characters · 4 KiB · 16 KiB, then refused |
| A provider's answer | 64 KiB and 10 seconds |
| A `Problem`'s message · a choice | 300 · 200 characters, then the call fails and the log says why |

## In another language

[`contract/v1/openapi.yaml`](contract/v1/openapi.yaml) is all you need: the calls, the headers, and signed examples to test with.

## Change the kit

- `go test ./...` runs all but the tests on Postgres. For those, set `OFFICE_EXT_TEST_DSN` to a role with an empty schema of its own, and add `-p 1`.
- `contract/v1/openapi.yaml` is a copy of Office's. To check it, set `OFFICE_CHECKOUT` to the folder of an Office checkout: `OFFICE_CHECKOUT=../office go test -run TheContractIsOffices .`
- To try the kit against a real Office, set `OFFICE_EXT_KIT` to the full path of this folder, then run `make test-it` in an Office checkout. Its tests `TestAServiceBuiltOnTheKitLivesItsLifeInOffice_Integration`, and those of `extension_kit_commands_it_test.go`, run `internal/realoffice`; without the variable they are skipped.
- An extension with a service in Go can have its tests run on GitHub by [`extension.yml`](.github/workflows/extension.yml): copy the four lines at its top.

MIT: see [LICENSE](LICENSE).
