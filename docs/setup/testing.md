# Set up Gmail with an app in "Testing"

The [README](../../README.md#set-up-gmail) describes a shorter way, with an app of the type
"Personal". Use this one if Google does not offer you that. The difference: you list yourself as
a test user, Google warns that the app is not verified, and you sign in again every 7 days.

Use the Google account whose mail you want to query, and stay in the same project all the way.

**1. Create a project.** Open <https://console.cloud.google.com/projectcreate>, call it
`mailsql` and choose "Create". Then check that its name is selected at the top of the page.

**2. Turn on the Gmail API.** Open
<https://console.cloud.google.com/apis/library/gmail.googleapis.com> and choose "Enable".

**3. Describe the app.** Open <https://console.cloud.google.com/auth/branding> and choose
"Get started". Then:
- App name: `mailsql`. Support email: your own address.
- Audience: "External". "Internal" only works with Google Workspace.
- Contact information: your own address.
- Agree to Google's policy and choose "Create".

Afterwards the page looks like this. The rest of it, such as the logo and the links, can stay
empty.

<img src="branding.png" width="560" alt="The Branding page, with the app name mailsql and a support email">

**4. Add yourself as a test user.** Open <https://console.cloud.google.com/auth/audience>,
choose "Add users" under "Test users", and enter your own Gmail address. Without this, Google
refuses the sign-in.

<img src="audience.png" width="560" alt="The Audience page: status Testing, user type External, and the button Add users">

"Publish app" may be grey, as it is here. That is fine: leave the status at "Testing". Google
then asks you to sign in again every 7 days.

**5. Create the key file.** Open <https://console.cloud.google.com/auth/clients>, choose
"Create client", then the application type "Desktop app", and "Create". Download the JSON file
right away, because Google may not offer it again later.

**6. Finish.** Put the file in place and sign in, as in steps 3 and 4 of the
[README](../../README.md#set-up-gmail). Google warns that it has not verified the app. It is
your own app, so continue (this may be under "Advanced").

If Google says "Access blocked" or "access_denied", add the address you sign in with under "Test
users" (step 4).
