# Phone notifications

A long run (deep research, a build you asked it to babysit) keeps going on the server when you close
the app. With notifications on, your phone gets a message when it finishes, if the app wasn't open.

Apple only delivers notifications for an app signed by a developer account, so this needs a one-time
setup. Nothing is sent without it.

## Set up

1. In the Apple Developer portal: **Certificates, Identifiers & Profiles → Keys → +**, tick
   **Apple Push Notifications service (APNs)**, create it and download the `.p8` file (you can only
   download it once). Note the **Key ID** (shown on the key) and your **Team ID** (Membership page).
2. Build the app with your team (`DEVELOPMENT_TEAM` in `ios/project.yml`). The Push Notifications
   capability is already in `ios/Bordo/Bordo.entitlements`.
3. Store the key as a secret and the two ids as settings:

       bordo secrets set BORDO_APNS_KEY < AuthKey_XXXXXXXXXX.p8     # lands in Infisical under /agent

   In `deploy/bordo/bordo.conf`:

       BORDO_APNS_KEY_ID=XXXXXXXXXX
       BORDO_APNS_TEAM_ID=YYYYYYYYYY
       BORDO_APNS_TOPIC=io.bordo.ios        # the app's bundle id

4. Restart the agent, open the app, and allow notifications when asked.

## What is sent

Only "Bordo finished" and the first 140 characters of the reply, only for a run that took longer than
20 seconds, and only when no app was attached at the end. Stopped runs send nothing. The text passes
through Apple's servers, so keep that in mind for sensitive replies.

Debug builds register with Apple's sandbox, release builds with production; the agent picks the right
host per device.

## Kinds and testing

Three kinds: **finished** and **failed** (only for runs longer than 20 seconds) and **approval** (the agent is
waiting for a decision). None is sent while the app is attached to that chat. The app can mute a kind per phone
when it registers (`POST /push/register` with `"mute": ["finished"]`). `POST /push/test` sends a test
notification and returns `{"sent": n, "problem": "..."}` explaining what is missing when nothing arrived.
