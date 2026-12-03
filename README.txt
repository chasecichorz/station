Station is radio automation for the terminal, made for screen reader users.

To start it, choose Station in the menu, or run: station
Press h inside the program for every key, one per line.
Press capital Q to quit. Ctrl+C is switched off so it cannot end a broadcast by accident.

FIRST TIME SETUP
Press o for options. Set your music folders, sound devices and stream details.
Press p to go back to the playlist, then capital R to scan your music.
Press f to search and Enter on a result to add it.

HOW IT WORKS WITH YOUR SCREEN READER
Station is full screen, with eight tabs: Playlist, Library, Carts, TeamTalk,
Recording, Options, History and Help. Tab and Shift Tab move between them.
The terminal cursor always sits on the selected line, so your screen reader
reads that line as you arrow. After Tab, the cursor is on the tab's title line.
Down arrow or Enter steps into the list. Enter on a title line never plays anything.
Events such as a new track appear on the bottom line and are spoken through
speech dispatcher. If you hear them twice, or want less speech, change
"Speak messages" in Options. Alerts also beep on the cue output.
The History tab keeps past messages.

TEAMTALK
Open TeamTalk normally, then press capital T in Station, or use the TeamTalk tab.
Station makes two private sound devices and moves TeamTalk onto them by itself.
You do not need to change TeamTalk's sound settings.
Callers go to the air and to you.
TeamTalk receives music, carts and your microphone, but never the callers,
so nobody hears themselves come back.
Use headphones. Callers coming out of speakers into your microphone is the one
loop Station cannot stop.
TeamTalk's own notification sounds and text to speech also go on the air, so
turn those off in TeamTalk while broadcasting.
Echo cancelling and noise reduction in TeamTalk can damage music, so turn those off too.
Turning the link off, or closing Station, puts TeamTalk back on your normal devices.

AZURACAST LIVE SHOWS
In AzuraCast, turn on Streamers and DJs for your station and create a streamer account.
Its Streamers page shows the server, DJ port and mount point.
In Station's Options tab, enter those as Stream server, Stream port and Stream mount point,
and the streamer's username and password as Stream user and Stream password.
Leave Stream format on mp3, because song titles only reach listeners with mp3.
Press e to go live. Station says "Connecting the stream", and then "Stream running"
once the server has really accepted it. Until you hear "Stream running" you are not
on the stream. After 20 seconds without it, Station tells you it is still trying.
Press w at any time: it says "streaming" or "stream not connected yet".
Press e again to hand back to AzuraCast's automation.
If the server refuses the username or password, the stream stops and says so.
For other trouble it keeps retrying, after 5 seconds, then 10, 20, 40 and every 60,
and tells you once when it drops and once a minute while it stays down.
"Encrypted stream connection" in Options sends the stream and password over HTTPS.
Only turn it on if your server offers HTTPS on the stream port.
Each song's artist and title are sent as it starts. Between songs,
the "Title between songs" option is sent instead. Carts do not change the title.

RECORDING
The Recording tab has an on or off switch for each format: FLAC, WAV, MP3, Opus,
Ogg Vorbis and AAC. Turn on as many as you like and each makes its own file.
With "Record whenever the stream is on", recording starts when you press e.
Files are written as the show happens, so a crash loses only the last moments.
If the recorder stops mid-show, a new file starts within a few seconds and you are alerted.
If the disk is full, recording stops and says so, since trying again cannot help.

IF SOMETHING GOES WRONG ON AIR
If the microphone stops working while open (unplugged, for example), Station tries
it once more. If it is still gone, Station closes it, brings the music back up and
tells you. Press m to open it again once it is plugged in.
If your local speakers or headphones stop taking sound, the stream and recordings
carry on, and Station tells you.
A track whose length Station could not read plays to its end before the next starts.
If the music drive is not connected when Station starts, the playlist is kept, with
those tracks marked "length not known" until the drive is back.

WHAT LISTENERS HEAR
The stream and recordings carry music, carts and the microphone.
Your screen reader, pre-listen and alarm beeps are never sent to them.
Callers are sent to listeners, but never back to TeamTalk.

WHERE FILES ARE
Everything is in /home/chase/.config/station
config.ini holds settings, including the stream password.
playlog holds one file per day listing what was played.
schedule.txt holds timed events. You create this file yourself.

SCHEDULE FILE
One event per line: when, time, action, then what the action needs.
Lines starting with a number sign are ignored.
The file is reloaded automatically every minute.

Examples:
hourly :00 cart f1
daily 08:00 load /home/chase/Music/morning.m3u8
mon,wed,fri 17:30 queue /home/chase/Music/promo.mp3
sat 06:00 automation on

cart plays a cart, f1 to f24, where f13 to f24 are Shift F1 to Shift F12.
load replaces the upcoming playlist. The track on the air keeps playing.
queue makes a file the next track.
automation turns automation on or off.

TO REBUILD AFTER CHANGING THE CODE
cd /home/chase/station
go build -o station .
