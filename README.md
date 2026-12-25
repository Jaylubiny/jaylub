## Jaylub

This repository is representing the source code behind website https://jaylub.com it is small website for starting company named jaylubiny.
Jaylubiny is not claimed as official compay yet and probably will not be for the next following 3-4 years couse of age restrictions of the employees.
We welcome any support or feedback on support@jaylub.com.


This readme specifically is for the creator of this website (preclik02) for notes of future updates or existing and yet comming routes or sub-domains of this webiste.
If you have any idea on update you can create issue on github or email us on support@jaylub.com (the response time should be within one day including weekends and holidays).







## ROUTES && SUB-DOMAINS

.com/pages/portfolio -> actually good portfolio

LATER ^

.com/updates

WORKING ON ^

jaylub.com (:8080)
/
/login
/logout
/about
/me
/settings (chat and typing test settings)
/terms
/contacts
/docs
/documentation
/game/test
/game/jaylive
/game/jaylive/state
/game/jaylive/start
/game/jaylive/shop
/game/jaylive/character
/game/jaylive/run
/game/jaylive/leaderboard
/game/jaylive/relics/merge
/game/jaylive/relics/sell
/typing
/typing/settings -> redirects to /settings#typing
/api/typing/score
/api/typing/leaderboard
/api/typing/user-stats
/wiki
/wiki/C
/wiki/jaylub
/pages
/pages/jayware
/pages/jayware/download
/pages/jayos
/pages/nullc
/pages/jaylub
/pages/services
/.well-known/discord
/chat
/chat/messages
/chat/send
/chat/files/<attachment-id>
/chat/gift-recipients
/chat/gift
/chat/gift/claim
/chat/relics
/chat/relic-trade
/chat/relic-trade/accept
/chat/relic-trade/cancel
/static/<file>
/web/static/<file>

company.jaylub.com (:8090)
/
/about
/terms
/login
/logout

email.jaylub.com (:9010)
/
/about
/me
/settings (chat settings)
/terms
/contacts
/docs
/documentation
/api/emails
/api/emails/html?id=<email-id> (sanitized, sandboxed HTML view of a styled email)
/api/emails/attachments/<attachment-id>
/api/emails/read
/api/emails/trash
/api/emails/restore
/api/emails/delete
/api/send (JSON, or multipart form with up to 10 attachments, 25 MB in total)
/api/webhooks/incoming (Cloudflare email worker and Resend webhooks)

music.jaylub.com (:9000)
/
/api/songs
/api/favorites
/api/playlists
/api/playlists/<id>
/api/playlists/<id>/songs
/api/upload
/api/stream

local network only, not in cloudflared (:9020)
/ (admin dashboard overview)
/users
/user?name=<username>
/music
/site
/admins
/login
/setup
See deploy/README.md for the dashboard setup.

DONE ^


## UPDATES

add bioms and maps with stronger or weaker emeies (and in future custom enemies for every biom)

optimize the fuck out of this

better chat experience and more secure chat

TowerTrack - run tracker for the game The Tower with parsed info into spreadsheet

bot sending message when an update is pushed to prod (on command by the owner - preclik02)

make boxes that drop relics, which permanently upgrades. You can also trade the relics in the shop (gift them).

make an irl turnament where people will get like a week or so to get the best run they can, with specific (new) character. Preferably after maps update, so harder enemies, weaker character and the best player wins like either financial support from our company or jaylive coins.

make `onlinegdb` like compiler

as some users say --> re-texture the `laser holub` and rename it to `laser pigeon`
