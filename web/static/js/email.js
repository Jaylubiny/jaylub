(() => {
  const app = document.querySelector(".email-app");
  if (!app) return;

  const mailbox = app.dataset.mailbox.toLowerCase();
  const list = document.querySelector("#email-list");
  const folderTitle = document.querySelector("#folder-title");
  const search = document.querySelector("#email-search");
  const notice = document.querySelector("#email-notice");
  const reader = document.querySelector("#email-reader");
  const readerEmpty = document.querySelector("#reader-empty");
  const workspace = document.querySelector(".email-workspace");
  const readerPanel = document.querySelector(".email-reader-panel");
  const composeModal = document.querySelector("#compose-modal");
  const composeForm = document.querySelector("#compose-form");
  const composeError = document.querySelector("#compose-error");
  const state = { folder: "inbox", emails: [], selectedId: null, loading: false };
  const htmlFrame = document.querySelector("#message-html");
  const messageBody = document.querySelector("#message-body");
  const remoteImagesBar = document.querySelector("#message-remote-images");
  // Emails whose remote images the reader chose to load during this visit.
  const remoteImagesAllowed = new Set();
  let shownHTMLSource = "";
  const MAX_ATTACHMENTS = 10;
  const MAX_ATTACHMENT_BYTES = 25 * 1024 * 1024;
  const composeFilesInput = document.querySelector("#compose-files");
  const composeAttachmentList = document.querySelector("#compose-attachment-list");
  const composeAttachmentTotal = document.querySelector("#compose-attachment-total");
  const composeSendButton = document.querySelector("#compose-send");
  let composeFiles = [];
  let sending = false;
  const titles = { inbox: "Inbox", sent: "Sent", trash: "Trash" };

  function showNotice(message) {
    notice.textContent = message;
  }

  function formatFileSize(value) {
    if (value < 1024) return `${value} B`;
    if (value < 1024 * 1024) return `${(value / 1024).toFixed(1)} KB`;
    return `${(value / (1024 * 1024)).toFixed(1)} MB`;
  }

  function selectedEmail() {
    return state.emails.find((email) => email.id === state.selectedId) || null;
  }

  function dateText(value) {
    const date = new Date(value);
    if (Number.isNaN(date.getTime())) return value || "";
    return new Intl.DateTimeFormat(undefined, { dateStyle: "medium", timeStyle: "short" }).format(date);
  }

  function emailOwner(email) {
    return state.folder === "sent" || (state.folder === "trash" && email.previous_folder === "sent")
      ? email.recipient
      : email.sender;
  }

  function renderReader() {
    const email = selectedEmail();
    if (!email) {
      clearHTMLFrame();
      reader.hidden = true;
      readerEmpty.hidden = false;
      workspace.classList.remove("has-selected-message");
      return;
    }

    workspace.classList.add("has-selected-message");
    readerEmpty.hidden = true;
    reader.hidden = false;
    document.querySelector("#message-subject").textContent = email.subject || "(no subject)";
    document.querySelector("#message-from").textContent = email.sender;
    document.querySelector("#message-to").textContent = email.recipient;
    document.querySelector("#message-date").textContent = dateText(email.timestamp);
    renderBody(email);
    const attachmentSection = document.querySelector("#message-attachments");
    const attachmentList = document.querySelector("#message-attachment-list");
    attachmentList.replaceChildren();
    // Inline images of an HTML email are already shown inside the message.
    const visibleAttachments = (email.attachments || []).filter((attachment) => !(email.has_html && attachment.inline));
    for (const attachment of visibleAttachments) {
      const item = document.createElement("li");
      const link = document.createElement("a");
      link.href = attachment.url;
      link.download = attachment.filename;
      link.textContent = attachment.filename;
      const details = document.createElement("span");
      details.textContent = `${attachment.mimeType} · ${formatFileSize(attachment.size)}`;
      item.append(link, details);
      attachmentList.append(item);
    }
    attachmentSection.hidden = !visibleAttachments.length;

    const actions = document.querySelector("#message-actions");
    actions.replaceChildren();
    actions.append(actionButton("Reply", () => replyTo(email)));
    if (state.folder !== "trash") {
      actions.append(actionButton("Move to trash", () => mutate("/api/emails/trash", { id: email.id }), true));
    }
  }

  function clearHTMLFrame() {
    if (shownHTMLSource) {
      htmlFrame.src = "about:blank";
      shownHTMLSource = "";
    }
    htmlFrame.hidden = true;
    remoteImagesBar.hidden = true;
  }

  function renderBody(email) {
    if (!email.has_html) {
      clearHTMLFrame();
      messageBody.hidden = false;
      messageBody.textContent = email.body;
      return;
    }

    messageBody.hidden = true;
    messageBody.textContent = "";
    htmlFrame.hidden = false;
    const allowImages = remoteImagesAllowed.has(email.id);
    const source = `/api/emails/html?id=${encodeURIComponent(email.id)}${allowImages ? "&images=1" : ""}`;
    // The mailbox refreshes every few seconds; only reload the frame when the
    // message or the image choice actually changed.
    if (source === shownHTMLSource) return;
    shownHTMLSource = source;
    htmlFrame.src = source;
    remoteImagesBar.hidden = true;
    if (!allowImages) checkRemoteImages(email.id, source);
  }

  async function checkRemoteImages(id, source) {
    try {
      const response = await fetch(source, { method: "HEAD", credentials: "same-origin" });
      if (shownHTMLSource !== source) return;
      remoteImagesBar.hidden = response.headers.get("X-Email-Remote-Images") !== "1";
    } catch {
      // Without the check the message still shows, just without the prompt.
    }
  }

  document.querySelector("#show-remote-images").addEventListener("click", () => {
    const email = selectedEmail();
    if (!email) return;
    remoteImagesAllowed.add(email.id);
    renderBody(email);
  });

  function replyTo(email) {
    const isOwnMessage = email.sender.toLowerCase() === mailbox;
    const recipient = isOwnMessage ? email.recipient : email.sender;
    const subject = email.subject.trim();
    composeForm.elements.to.value = recipient;
    composeForm.elements.subject.value = /^re:/i.test(subject) ? subject : `Re: ${subject}`;
    composeForm.elements.body.value = `\n\nOn ${dateText(email.timestamp)}, ${email.sender} wrote:\n> ${email.body.replace(/\r\n?/g, "\n").split("\n").join("\n> ")}`;
    setComposeFiles([]);
    composeError.textContent = "";
    composeModal.showModal();
    composeForm.elements.body.focus();
  }

  function actionButton(label, callback, danger = false) {
    const button = document.createElement("button");
    button.className = `email-action${danger ? " is-danger" : ""}`;
    button.type = "button";
    button.textContent = label;
    button.addEventListener("click", callback);
    return button;
  }

  function renderList() {
    const query = search.value.trim().toLowerCase();
    const emails = state.emails.filter((email) => {
      const correctOwner = state.folder === "sent"
        ? email.sender.toLowerCase() === mailbox
        : state.folder === "trash"
          ? email.previous_folder === "sent"
            ? email.sender.toLowerCase() === mailbox
            : email.recipient.toLowerCase() === mailbox
          : email.recipient.toLowerCase() === mailbox;
      const matchesSearch = !query || [email.sender, email.recipient, email.subject, email.body]
        .some((value) => value.toLowerCase().includes(query));
      return correctOwner && matchesSearch;
    });
    list.replaceChildren();

    if (!emails.length) {
      const empty = document.createElement("p");
      empty.className = "email-state";
      empty.textContent = query ? "No matching messages." : `No messages in ${titles[state.folder].toLowerCase()}.`;
      list.append(empty);
      if (!emails.some((email) => email.id === state.selectedId)) {
        state.selectedId = null;
        renderReader();
      }
      return;
    }

    for (const email of emails) {
      const row = document.createElement("button");
      row.className = `email-row${email.read ? "" : " unread"}${email.id === state.selectedId ? " is-selected" : ""}`;
      row.type = "button";
      row.setAttribute("role", "listitem");

      const sender = document.createElement("span");
      sender.className = "email-row-sender";
      sender.textContent = emailOwner(email);
      const date = document.createElement("time");
      date.className = "email-row-date";
      date.dateTime = email.timestamp;
      date.textContent = dateText(email.timestamp);
      const subject = document.createElement("span");
      subject.className = "email-row-subject";
      subject.textContent = email.subject || "(no subject)";
      const snippet = document.createElement("span");
      snippet.className = "email-row-snippet";
      snippet.textContent = email.body.replace(/\s+/g, " ").trim();
      row.append(sender, date, subject, snippet);
      row.addEventListener("click", async () => {
        state.selectedId = email.id;
        renderList();
        renderReader();
        const isPhoneLayout = window.matchMedia("(max-width: 760px)").matches;
        // Phones swap the list for the reader, so it slides in; desktop just lifts the new message in.
        window.JaylubMotion?.play(reader, isPhoneLayout ? "slide-from-right" : "fade-up");
        if (isPhoneLayout) {
          readerPanel.scrollIntoView({ block: "start" });
        }
        if (!email.read) {
          try {
            await request("/api/emails/read", { method: "POST", body: JSON.stringify({ id: email.id, read: true }) });
            email.read = true;
            renderList();
          } catch (error) {
            showNotice(error.message);
          }
        }
      });
      list.append(row);
    }
  }

  async function request(url, options = {}) {
    const response = await fetch(url, {
      credentials: "same-origin",
      ...options,
      headers: { ...(options.body && !(options.body instanceof FormData) ? { "Content-Type": "application/json" } : {}), ...options.headers },
    });
    if (!response.ok) {
      const detail = (await response.text()).trim();
      throw new Error(detail || `Request failed (${response.status})`);
    }
    return response.status === 204 ? null : response.json();
  }

  async function loadMailbox() {
    if (state.loading) return;
    state.loading = true;
    try {
      const emails = await request(`/api/emails?folder=${encodeURIComponent(state.folder)}`);
      state.emails = emails;
      folderTitle.textContent = titles[state.folder];
      renderList();
      renderReader();
      showNotice("");
    } catch (error) {
      list.replaceChildren();
      const failure = document.createElement("p");
      failure.className = "email-state";
      failure.textContent = `Could not load mail: ${error.message}`;
      list.append(failure);
      showNotice("");
    } finally {
      state.loading = false;
    }
  }

  async function mutate(endpoint, payload) {
    try {
      await request(endpoint, { method: "POST", body: JSON.stringify(payload) });
      state.selectedId = null;
      await loadMailbox();
      showNotice("Mailbox updated.");
    } catch (error) {
      showNotice(error.message);
    }
  }

  document.querySelectorAll("[data-folder]").forEach((button) => {
    button.addEventListener("click", () => {
      state.folder = button.dataset.folder;
      state.selectedId = null;
      workspace.classList.remove("has-selected-message");
      document.querySelectorAll("[data-folder]").forEach((item) => {
        const active = item === button;
        item.classList.toggle("is-active", active);
        if (active) item.setAttribute("aria-current", "page");
        else item.removeAttribute("aria-current");
      });
      loadMailbox();
    });
  });

  document.querySelector("#refresh-email").addEventListener("click", loadMailbox);
  document.querySelector("#back-to-messages").addEventListener("click", () => {
    workspace.classList.remove("has-selected-message");
    state.selectedId = null;
    renderList();
    renderReader();
    window.JaylubMotion?.play(document.querySelector(".email-list-panel"), "slide-from-left");
  });
  search.addEventListener("input", renderList);
  document.querySelector("#open-compose").addEventListener("click", () => {
    composeError.textContent = "";
    composeModal.showModal();
    composeForm.elements.to.focus();
  });
  document.querySelector("#close-compose").addEventListener("click", () => composeModal.close());
  composeModal.addEventListener("click", (event) => {
    if (event.target === composeModal) composeModal.close();
  });

  function attachmentProblem(files) {
    if (files.length > MAX_ATTACHMENTS) return `You can attach up to ${MAX_ATTACHMENTS} files.`;
    if (files.some((file) => file.size === 0)) return "Attachments cannot be empty files.";
    const total = files.reduce((sum, file) => sum + file.size, 0);
    if (total > MAX_ATTACHMENT_BYTES) return `Attachments total ${formatFileSize(total)}; the limit is 25 MB.`;
    return "";
  }

  function setComposeFiles(files) {
    composeFiles = files;
    composeAttachmentList.replaceChildren();
    for (const file of composeFiles) {
      const item = document.createElement("li");
      const name = document.createElement("span");
      name.className = "email-compose-attachment-name";
      name.textContent = file.name;
      const size = document.createElement("span");
      size.className = "email-compose-attachment-size";
      size.textContent = formatFileSize(file.size);
      const remove = document.createElement("button");
      remove.type = "button";
      remove.className = "email-compose-attachment-remove";
      remove.setAttribute("aria-label", `Remove ${file.name}`);
      remove.textContent = "×";
      remove.disabled = sending;
      remove.addEventListener("click", () => setComposeFiles(composeFiles.filter((other) => other !== file)));
      item.append(name, size, remove);
      composeAttachmentList.append(item);
    }
    const total = composeFiles.reduce((sum, file) => sum + file.size, 0);
    composeAttachmentTotal.textContent = composeFiles.length
      ? `${composeFiles.length} file${composeFiles.length === 1 ? "" : "s"} · ${formatFileSize(total)} of 25 MB`
      : "Up to 10 files, 25 MB in total";
    const problem = attachmentProblem(composeFiles);
    composeAttachmentTotal.classList.toggle("is-over-limit", Boolean(problem));
    composeError.textContent = problem;
  }

  composeFilesInput.addEventListener("change", () => {
    const known = new Set(composeFiles.map((file) => `${file.name}|${file.size}|${file.lastModified}`));
    const added = [...composeFilesInput.files].filter((file) => !known.has(`${file.name}|${file.size}|${file.lastModified}`));
    composeFilesInput.value = "";
    setComposeFiles([...composeFiles, ...added]);
  });

  // XMLHttpRequest reports upload progress, which matters for large files.
  function sendWithProgress(formData) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      xhr.open("POST", "/api/send");
      xhr.withCredentials = true;
      xhr.upload.addEventListener("progress", (event) => {
        if (!event.lengthComputable) return;
        const percent = Math.min(100, Math.round((event.loaded / event.total) * 100));
        composeSendButton.textContent = percent < 100 ? `Uploading ${percent}%` : "Sending…";
      });
      xhr.addEventListener("load", () => {
        if (xhr.status >= 200 && xhr.status < 300) resolve();
        else reject(new Error(xhr.responseText.trim() || `Request failed (${xhr.status})`));
      });
      xhr.addEventListener("error", () => reject(new Error("Network error while sending. Please try again.")));
      xhr.addEventListener("timeout", () => reject(new Error("Sending timed out. Please try again.")));
      xhr.send(formData);
    });
  }

  function setSending(value) {
    sending = value;
    composeSendButton.disabled = value;
    composeFilesInput.disabled = value;
    composeSendButton.textContent = value ? "Sending…" : "Send";
    composeAttachmentList.querySelectorAll("button").forEach((button) => { button.disabled = value; });
  }

  composeForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (sending) return;
    composeError.textContent = "";
    const problem = attachmentProblem(composeFiles);
    if (problem) {
      composeError.textContent = problem;
      return;
    }
    const fields = Object.fromEntries(["to", "subject", "body"].map((name) => [name, composeForm.elements[name].value]));
    setSending(true);
    try {
      if (composeFiles.length) {
        const formData = new FormData();
        for (const [name, value] of Object.entries(fields)) formData.append(name, value);
        for (const file of composeFiles) formData.append("attachments", file, file.name);
        await sendWithProgress(formData);
      } else {
        await request("/api/send", { method: "POST", body: JSON.stringify(fields) });
      }
      composeForm.reset();
      setComposeFiles([]);
      composeModal.close();
      showNotice("Email sent.");
      state.folder = "sent";
      state.selectedId = null;
      document.querySelector('[data-folder="sent"]').click();
    } catch (error) {
      composeError.textContent = error.message;
    } finally {
      setSending(false);
    }
  });

  loadMailbox();
  window.setInterval(loadMailbox, 10000);
})();
