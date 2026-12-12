# Jellyfin apps

Couchside can answer as a Jellyfin server, so the Jellyfin app from your TV's
own store plays your movies, shows and live TV. It's off until you turn it on.

It's a translation of Couchside's own library, profiles and player, not a
second server: what you watch in a Jellyfin app shows up in Couchside's
Continue Watching, and the other way round. Couchside isn't affiliated with
the Jellyfin project.

## Turn it on

Set `COUCHSIDE_JELLYFIN=true`, or use **Settings → Server → Let Jellyfin apps connect**
and restart. With Helm, set `jellyfin.enabled=true`.

**Roku** needs nothing more. **LG** does: its app is only a frame around
Jellyfin's web client, which a Jellyfin server normally serves.

### The web client, for LG

Couchside doesn't include Jellyfin's web client; put a copy on the server.

- **Helm:** nothing to do. An init container copies it from Jellyfin's image
  (`jellyfin.webClient.image`).
- **Docker:** copy it into the data volume once. The volume is
  `couchside_data` with the compose file in a folder named `couchside`
  (`docker volume ls` shows yours):

  ```sh
  docker run --rm --entrypoint cp -v couchside_data:/data \
    jellyfin/jellyfin:12.4 -rT /jellyfin/jellyfin-web /data/jellyfin-web
  ```

- **Elsewhere:** take the `jellyfin-web` folder from a Jellyfin 12.4 download
  and put it in Couchside's data folder, or point `COUCHSIDE_JELLYFIN_WEB` at it.

Use version 12.4, the one Couchside answers as. `http://<server>:8080/web/`
should then open Jellyfin's sign-in page in a browser.

This folder is served to anyone who can reach the server, and its scripts run
at Couchside's own address. Only put Jellyfin's own files in it.

## Connect

1. Install **Jellyfin** from the Roku Channel Store or the LG Content Store.
2. Enter the server's address with its port, e.g. `http://192.168.1.20:8080`.
   The app can also find it by itself, when Couchside is on the LAN directly
   (not behind Docker's or Kubernetes' network: that needs host networking, as
   for Couchside's own TV apps) and UDP port 7359 is open.
3. Pick your profile. One without a password signs in with the password left
   empty.

**Quick Connect** saves typing a password on the TV: the app shows a code;
enter it at `http://<server>:8080/link` while signed in to Couchside. A profile
with two-step sign-in has to use this, since the apps can't ask for the code.
A profile that must choose a new password does that in Couchside first.

A TV stays signed in until you sign out there, or end its session under
**Settings → Account** (admins: **Accounts**).

## What works

- Movies and TV shows, resume, Next Up, watched marks, favourites (your
  Couchside list), cast, search, versions, parts and extras.
- Live TV channels and the guide, including your own channels.
- Direct play when the TV can play the file, otherwise Couchside converts what
  it has to. Text subtitles; picture subtitles (PGS, DVD) are burned in.
- Skip intro and credits, commercial breaks, chapters and preview thumbnails,
  where the app supports them.
- A profile's library and rating limits.

## What doesn't

- Scheduling recordings, and managing the server: use Couchside. Finished
  recordings are in TV Shows.
- Music, photos, collections, playlists, SyncPlay, casting to another device,
  and Jellyfin plugins.
- The optimized copies Couchside makes aren't used.

## When something's wrong

Settings → System → Console has a line for each kind of request an app made
that Couchside doesn't know ("a Jellyfin app asked for something Couchside
doesn't have"). `GET /socket` is expected. Include the others in a bug report,
with the app and its version.
