# Project Conch

When a work order is assigned to you, your phone gets an alert and your Govee
bulbs blink red until you tap **Acknowledge**.

```
work email -> Power Automate -> ntfy -> Project Conch -> bulbs blink red
                                             |
                                             +--> ntfy -> your phone [Acknowledge]
```

- Use as many bulbs as you like, chosen by their names in the Govee Home app.
- Each work order is tracked separately. The bulbs stop when none are left.
- The bulbs stop after 30 minutes on their own, but the task stays open.
- If you don't respond, the phone alert repeats every 10 minutes, up to 3 times.
- Each bulb goes back to the color and brightness it had before.
- Open tasks survive a restart. Alerts sent while the program was off are picked
  up when it returns (ntfy keeps them for about 12 hours).
- Phone alerts contain only the work order number.

**Contents**

1. [What you need](#1-what-you-need)
2. [Set up your bulbs](#2-set-up-your-bulbs)
3. [Set up your phone](#3-set-up-your-phone)
4. [Connect your work email](#4-connect-your-work-email)
5. [Run it all the time on a Raspberry Pi](#5-run-it-all-the-time-on-a-raspberry-pi)
6. [Useful commands](#6-useful-commands)
7. [Settings you can change](#7-settings-you-can-change)
8. [Fixing problems](#8-fixing-problems)
9. [Sharing this with someone else](#9-sharing-this-with-someone-else)
10. [Changing the code](#10-changing-the-code)

---

## 1. What you need

- One or more **Govee bulbs** already working in the Govee Home app
- A **Windows** or **Linux** PC for setup
- A phone with the free **ntfy** app
- A work email in **Outlook / Microsoft 365**
- A **Raspberry Pi** on your home network (optional, so it runs when your PC is off)

**Download the program.** On this project's GitHub page, click **Releases** on the
right and download `project-conch.zip`. Right-click it, choose **Extract All**, and
use the `project-conch` folder inside. Don't use the green **Code** > **Download
ZIP** button, because that copy has no program in it. Windows may warn you that it
doesn't recognize the program, because it isn't signed.

**Get a Govee API key.** In the Govee Home app, go to profile > settings > **Apply
for API Key**. Govee emails it to you. It lets the program find your bulbs by name.

**Turn on LAN Control if you have it.** In the Govee Home app, open each bulb's
settings and look for **LAN Control**. No such switch? That's fine. The bulbs are
controlled through Govee's cloud instead:

| | LAN Control | Govee's cloud |
|---|---|---|
| Blink speed | Changes every second | Changes every 3 seconds |
| Needs an API key | Only to use bulb names | Yes |
| After a scene or animation | Goes back to a plain color | Goes back to a plain color |

## 2. Set up your bulbs

Open the `project-conch` folder in File Explorer, type `powershell` in the address
bar and press Enter. Every PowerShell command in this guide is run from there.

```powershell
.\bin\conch.exe setup
```

It asks a few questions and saves your answers in a file called `.env`. When it
asks which bulbs to use, type the numbers **from the list on your screen**, such as
`1,3`. They may not match the numbers in your bulbs' names.

Then test it. The bulbs should blink red for 10 seconds and go back to normal:

```powershell
.\bin\conch.exe test-blink
```

If Windows asks about the firewall, allow **private networks**.

## 3. Set up your phone

Setup made you three private channels, called topics. The names look alike, so be
careful which one you use:

| Name in `.env` | What it's for | Where it goes |
|---|---|---|
| `NTFY_NOTIFY_TOPIC` | Alerts to your phone | The ntfy app |
| `NTFY_ALERT_TOPIC` | New work orders coming in | Power Automate |
| `NTFY_ACK_TOPIC` | Your Acknowledge taps | Nowhere, it's automatic |

**Treat these names like passwords.** Anyone who has them can see or set off your
alerts.

1. Copy the name your phone needs:

   ```powershell
   ((Get-Content .env | Where-Object { $_ -match '^NTFY_NOTIFY_TOPIC=.' } | Select-Object -Last 1) -split '=',2)[1].Trim() | Set-Clipboard
   ```

2. Paste it into a note or email to yourself, and open that on your phone.
3. In the ntfy app, tap **+**, paste the name, leave **Use another server** off and
   tap **Subscribe**. You don't need an account.
4. Allow notifications for ntfy in your phone's settings.

Then send a test. You have 2 minutes to tap **Acknowledge**. On iPhone, press and
hold the notification to see the button.

```powershell
.\bin\conch.exe test-alert
```

## 4. Connect your work email

> **Ask first.** This sends work order numbers from your work account to ntfy, an
> outside service. Get your company's okay before you turn it on. If something is
> blocked by policy, ask IT instead of working around it.

### Power Automate with the standard email step (recommended)

This doesn't use any premium steps.

1. Copy your private ntfy email address:

   ```powershell
   "ntfy-" + ((Get-Content .env | Where-Object { $_ -match '^NTFY_ALERT_TOPIC=.' } | Select-Object -Last 1) -split '=',2)[1].Trim() + "@ntfy.sh" | Set-Clipboard
   ```

2. Go to [make.powerautomate.com](https://make.powerautomate.com) and sign in with
   your work account.
3. Click **Create** > **Automated cloud flow**. Name it `Project Conch`, search for
   the trigger **When a new email arrives (V3)** from Office 365 Outlook, select it
   and click **Create**.
4. Click the trigger. If it asks for a connection, sign in with your work account.
   Click **Show all** and fill in:
   - **From:** the address your work orders come from, such as `tasks@example.com`
   - **Subject Filter:** words that are in every work order subject, such as
     `assigned to you`
5. Click **+** under the trigger > **Add an action** > **Send an email (V2)** from
   Office 365 Outlook. Fill in:
   - **To:** paste the address from step 1
   - **Subject:** click the lightning bolt and choose **Subject**
   - **Body:** click the lightning bolt and choose **Subject** again. Don't choose
     Body, or the whole work email is sent to ntfy.
6. Click **Save**.

The work order number has to be in the subject, because that's all that gets sent.

**Test it:** start the program with `.\bin\conch.exe run`. Add your personal email
address to **From** in the trigger and save. Then, from your personal email, send
your work address a message with the subject `WOT0000001 assigned to you`, using
your own number format. Your bulbs and phone should react within a few minutes.
Remove your personal address from the flow afterwards.

### Other ways

- **Power Automate's HTTP step** needs a Premium license. Use method `POST`, URI
  `https://ntfy.sh/YOUR_NTFY_ALERT_TOPIC`, and **Subject** as the body.
- **Microsoft Graph** lets the program check your inbox itself, and reading the email
  also acknowledges the task. It needs an Entra app registration with the delegated
  **Mail.Read** permission and public client flows allowed, which IT often has to
  set up. Set `GRAPH_ENABLED=true`, `GRAPH_CLIENT_ID` and `GRAPH_TENANT_ID` in
  `.env`, then run the `login` command once.

## 5. Run it all the time on a Raspberry Pi

On your PC, alerts only work while `.\bin\conch.exe run` is open. A Pi can run the
program all day and start it again after a power cut.

In these commands, replace `pi` with your Pi's username, and `raspberrypi.local`
with its name or IP address if yours is different.

**1. Find out which version your Pi needs:**

```powershell
ssh pi@raspberrypi.local "uname -m"
```

`aarch64` needs `conch-arm64`. `armv7l` needs `conch-armv7`.

**2. Copy the files over.** Change `conch-arm64` if you need the other version:

```powershell
ssh pi@raspberrypi.local "mkdir -p project-conch"
```

```powershell
scp bin/conch-arm64 pi@raspberrypi.local:project-conch/conch
```

```powershell
scp .env deploy/project-conch.service pi@raspberrypi.local:project-conch/
```

**3. Connect to the Pi and test it:**

```powershell
ssh pi@raspberrypi.local
```

```bash
cd ~/project-conch
chmod +x conch && chmod 600 .env
./conch check
./conch test-alert
```

**4. Make it start by itself.** The first line puts your username in the service
file:

```bash
sed -i "s|^User=pi|User=$USER|; s|/home/pi/|$HOME/|g" project-conch.service
sudo cp project-conch.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now project-conch
systemctl status project-conch
```

It should say **active (running)**. Press `q` to get out.

**Run it in only one place.** Stop the copy on your PC once the Pi is working, or
you'll get every alert twice.

## 6. Useful commands

### On the PC

To start the program, double-click **Start Project Conch.bat** in the `project-conch`
folder and keep the window open. Press **Ctrl+C** to stop it. If it asks
"Terminate batch job", type `Y` and press Enter.

Run these in PowerShell from the `project-conch` folder.

| Command | What it does |
|---|---|
| `.\bin\conch.exe setup` | Pick bulbs and change answers. Press Enter to keep an answer |
| `.\bin\conch.exe bulbs` | List your bulbs by name |
| `.\bin\conch.exe check` | Check your settings without starting anything |
| `.\bin\conch.exe test-blink` | Blink the bulbs for 10 seconds |
| `.\bin\conch.exe test-alert` | Send a fake task to your phone and bulbs |
| `.\bin\conch.exe run` | Start the program. Press **Ctrl+C** to stop it |
| `.\bin\conch.exe login` | Sign in to Microsoft (only for Microsoft Graph) |
| `notepad .env` | Open your settings |

### On the Pi

The same commands work there from `~/project-conch`, written as `./conch check`.
These manage the copy that runs by itself:

| Command | What it does |
|---|---|
| `systemctl status project-conch` | Is it running? |
| `journalctl -u project-conch -f` | Watch what it's doing. Press **Ctrl+C** to stop watching |
| `journalctl -u project-conch -n 50` | Show the last 50 lines |
| `sudo systemctl restart project-conch` | Restart it, needed after changing `.env` |
| `sudo systemctl stop project-conch` | Stop it until the next restart of the Pi |
| `sudo systemctl start project-conch` | Start it again |
| `sudo systemctl disable --now project-conch` | Stop it and don't start it by itself |
| `nano ~/project-conch/.env` | Change settings. **Ctrl+O**, Enter to save, **Ctrl+X** to leave |

### Send a fake work order

With the program running, this acts like a new work order without using email:

```powershell
curl.exe -d "WOT0000001 assigned to you" https://ntfy.sh/YOUR_NTFY_ALERT_TOPIC
```

### Put a new version on the Pi

Stop it on the Pi first (`sudo systemctl stop project-conch`), copy the new file
from the PC, then start it again (`sudo systemctl start project-conch`):

```powershell
scp bin/conch-arm64 pi@raspberrypi.local:project-conch/conch
```

## 7. Settings you can change

These are in `.env`. Restart the program after changing them.

| Setting | What it does | Normal value |
|---|---|---|
| `GOVEE_BULBS` | Bulbs to blink, such as `Living Room 1, Kitchen` | |
| `AFTER_ACK` | `restore` (back to how they were), `off` or `none` | `restore` |
| `BLINK_MAX_MINUTES` | Stop blinking after this long | `30` |
| `BLINK_INTERVAL_SECONDS` | Blink speed with LAN Control | `1.0` |
| `BLINK_INTERVAL_SECONDS_CLOUD` | Blink speed through Govee's cloud | `3.0` |
| `REMIND_MINUTES` | Minutes between repeat phone alerts | `10` |
| `REMIND_MAX` | How many repeats (`0` for none) | `3` |
| `TASK_ID_REGEX` | What a work order number looks like | `\bWOT\d+` |

If you rename a bulb in the Govee app, change it in `GOVEE_BULBS` too. The program
on the Pi has its own copy of `.env`, so make the change there as well.

With Power Automate, the flow decides which emails count, so change the sender or
subject words there. The `MAIL_...` settings are only for Microsoft Graph.

## 8. Fixing problems

| Problem | What to try |
|---|---|
| `conch.exe is not recognized` | PowerShell is in the wrong folder. Open it from the `project-conch` folder |
| No bulbs found | Add a Govee API key with `setup`. Check that the bulbs have power and the PC is on the same Wi-Fi |
| A bulb is listed but doesn't blink | See if you can control it in the Govee Home app. `bulbs` doesn't show whether a bulb is offline |
| Bulbs with LAN Control aren't found | Turn off your VPN and allow the program through the firewall on private networks |
| No phone alert, and the topic is empty in ntfy | You may have subscribed to the wrong topic. Your phone needs `NTFY_NOTIFY_TOPIC` |
| No phone alert, but it's listed in ntfy | Allow notifications for ntfy, and check Focus or Do Not Disturb |
| A work order didn't set anything off | Open the flow in Power Automate and check its run history (below) |
| Every alert comes twice | The program is running in two places. Stop one |

**Reading the flow's run history:**

- **No runs:** the email didn't match **From** or **Subject Filter**, or it went to a
  folder other than the Inbox.
- **Failed:** open the run to see the error.
- **Succeeded, but no alert:** check that the program is running, and that **To** is
  your `NTFY_ALERT_TOPIC` address. An "undeliverable" email in your work inbox means
  your company blocks mail to outside addresses, so talk to IT.

## 9. Sharing this with someone else

Send them the link to this project's GitHub page. If it's private, invite them first
under **Settings** > **Collaborators**. They download the zip from **Releases**.

If you hand over your own folder instead, take these files out first. They hold your
keys and your data:

- `.env`
- `bulbs.json`
- `state.json`
- `graph-token.json`

Everyone needs their own Govee API key and their own topics. If two people share
topics, they get each other's alerts.

They should start at [What you need](#1-what-you-need) and run `setup`, which makes
their own `.env`. Setup also asks which address their work orders come from and what
their work order numbers start with.

Git already leaves out those files because of `.gitignore`. It also leaves out the
`bin` folder, so the programs go in the zip under **Releases**.

## 10. Changing the code

You need [Go](https://go.dev/dl/). Nothing else is used. Test your changes, then
build each version from PowerShell:

```powershell
go test ./...
```

```powershell
$env:CGO_ENABLED="0"; $env:GOOS="windows"; $env:GOARCH="amd64"; go build -o bin/conch.exe .
```

```powershell
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="arm64"; go build -o bin/conch-arm64 .
```

```powershell
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="arm"; $env:GOARM="7"; go build -o bin/conch-armv7 .
```

Close that PowerShell window afterwards, or `go test` will try to use the Pi settings.

| File | What it does |
|---|---|
| `app.go` | Blink loop, reminders, acknowledgments |
| `bulbs.go` | Matches bulb names to bulbs |
| `config.go` | Reads `.env` |
| `setup.go` | The `setup` questions |
| `store.go` | Open tasks, saved to `state.json` |
| `govee.go` | Bulb control, on your network and through the cloud |
| `ntfy.go` | Phone alerts, button taps, incoming work orders |
| `graph.go` | Optional inbox watching |
| `http.go` | Optional local API: `/alert`, `/ack`, `/status` |

An Alexa sound would go in `Alert()` in `app.go`.
