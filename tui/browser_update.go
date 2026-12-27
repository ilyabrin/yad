package tui

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/key"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/ilyabrin/disk"
	"github.com/ilyabrin/yad/internal/i18n"
)

func (m BrowserModel) Init() tea.Cmd {
	return m.reloadCmd()
}

// reloadCmd reloads the current directory at the current offset.
func (m BrowserModel) reloadCmd() tea.Cmd {
	return tea.Batch(m.loadDir(m.path, m.offset), m.spinner.Tick)
}

// openDir navigates to directory p. The filter belongs to the listing it was
// typed over, so it is cleared here rather than carried into the new one.
func (m BrowserModel) openDir(p string) (BrowserModel, tea.Cmd) {
	m.path = p
	m.offset = 0
	m.filter = ""
	m.filterInput.SetValue("")
	m.loading = true
	return m, m.reloadCmd()
}

// loadDir returns a Cmd that fetches directory contents.
func (m BrowserModel) loadDir(p string, offset int) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), timeoutMeta)
		defer cancel()

		opts := &disk.ResourceOptions{
			Limit:  pageSize,
			Offset: offset,
			Sort:   m.sort,
		}
		resource, errResp := m.client.GetMetadataWithOptions(ctx, p, opts)
		if errResp != nil {
			return loadedMsg{path: p, err: newAPIError(errResp)}
		}

		var entries []entry
		total := 0
		if resource.Embedded != nil {
			total = resource.Embedded.Total
			for _, r := range resource.Embedded.Items {
				entries = append(entries, entry{resource: r})
			}
		}
		return loadedMsg{path: p, entries: entries, total: total}
	}
}

func (m BrowserModel) Update(msg tea.Msg) (BrowserModel, tea.Cmd) {
	switch msg := msg.(type) {

	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height

	case spinner.TickMsg:
		if m.loading {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, cmd
		}

	case loadedMsg:
		m.loading = false
		if msg.err != nil {
			if isAuthError(msg.err) {
				return m, func() tea.Msg { return tryRefreshMsg{origErr: msg.err} }
			}
			if fe := asFatalErrorMsg(msg.err); fe != nil {
				return m, func() tea.Msg { return *fe }
			}
			// Saved path no longer exists — silently fall back to root
			// rather than showing an error on startup.
			if m.path != "/" && m.path != "disk:/" && m.offset == 0 {
				return m.openDir("/")
			}
			m.err = msg.err
			return m, nil
		}
		m.path = msg.path
		m.entries = msg.entries
		m.total = msg.total
		if m.cursorAfterLoad < 0 {
			m.cursor = max(0, len(m.entries)-1)
		} else if m.cursorAfterLoad < len(m.entries) {
			m.cursor = m.cursorAfterLoad
		} else {
			m.cursor = 0
		}
		m.cursorAfterLoad = 0
		m.clampCursor()

	case deleteDoneMsg:
		if msg.err != nil {
			m.pendingDelete = nil
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		if len(m.pendingDelete) > 0 {
			next := m.pendingDelete[0]
			m.pendingDelete = m.pendingDelete[1:]
			return m, cmdDelete(m.client, next)
		}
		m.mode = modeNormal
		m.selected = nil
		m.loading = true
		return m, m.reloadCmd()

	case mkdirDoneMsg:
		if msg.err != nil {
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		m.mode = modeNormal
		m.loading = true
		return m, m.reloadCmd()

	case renameDoneMsg:
		if msg.err != nil {
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		m.mode = modeNormal
		m.loading = true
		return m, m.reloadCmd()

	case publishDoneMsg:
		if msg.err != nil {
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		m.mode = modePublicURL
		m.publicURL = msg.publicURL
		m.linkProtection = msg.protection
		m.loading = true
		return m, m.reloadCmd()

	case unpublishDoneMsg:
		if msg.err != nil {
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		m.loading = true
		m.mode = modeNormal
		return m, m.reloadCmd()

	case uploadFromURLDoneMsg:
		if msg.err != nil {
			// Clear the spinner started when the upload was dispatched,
			// otherwise it keeps running behind the error message.
			m.loading = false
			return m.showMessage(iconErr+" "+msg.err.Error(), true), nil
		}
		m.loading = true
		return m, m.reloadCmd()

	case clipboardDoneMsg:
		if msg.err != nil {
			return m.showMessage(iconErr+i18n.T("browser.cannot_copy_to_clipboard")+msg.err.Error(), true), nil
		}
		return m.showMessage(iconOK+i18n.T("browser.url_copied_to_clipboard"), false), nil

	case uploadStartedMsg:
		m.uploadCh = msg.ch
		m.uploadDone = msg.done
		return m, cmdWaitUpload(m.uploadCh, m.uploadDone)

	case uploadProgressMsg:
		m.progress.Current = msg.BytesUploaded
		m.progress.Total = msg.TotalBytes
		m.progress.Percentage = msg.Percentage
		return m, cmdWaitUpload(m.uploadCh, m.uploadDone)

	case uploadDoneMsg:
		m.uploadCh = nil
		m.uploadDone = nil
		if msg.err != nil {
			m.progress.Err = msg.err
			m.progress.Done = true
			return m, nil
		}
		m.progress.Done = true
		m.loading = true
		m.mode = modeNormal
		return m, m.reloadCmd()

	case downloadProgressMsg:
		m.progress.Current = msg.BytesDownloaded
		m.progress.Total = msg.TotalBytes
		m.progress.Percentage = msg.Percentage
		return m, cmdWaitDownload(m.dlCh, m.dlDone)

	case downloadDoneMsg:
		m.dlCh = nil
		m.dlDone = nil
		if msg.err != nil {
			m.pendingDownloads = nil
			m.progress.Err = msg.err
			m.progress.Done = true
			return m, nil
		}
		if len(m.pendingDownloads) > 0 {
			next := m.pendingDownloads[0]
			m.pendingDownloads = m.pendingDownloads[1:]
			localPath := path.Join(m.downloadDir, path.Base(next))
			filename := path.Base(next)
			m.progress = ProgressOverlay{Title: i18n.T("browser.downloading"), Filename: filename}
			return m, cmdStartDownload(m.client, next, localPath, filename)
		}
		m.selected = nil
		m.downloadDir = ""
		m.progress.Done = true

	case downloadStartedMsg:
		m.dlCh = msg.ch
		m.dlDone = msg.done
		return m, cmdWaitDownload(m.dlCh, m.dlDone)

	case tea.KeyMsg:
		return m.handleKey(msg)
	}

	return m, nil
}

func (m BrowserModel) handleKey(msg tea.KeyMsg) (BrowserModel, tea.Cmd) {
	switch m.mode {

	case modeMessage:
		m.mode = modeNormal
		m.message = ""
		return m, nil

	case modeConfirmDelete:
		newDlg, confirmed, done := m.confirm.Update(msg)
		m.confirm = newDlg
		if done {
			if e, ok := m.currentEntry(); confirmed && ok {
				m.mode = modeNormal
				return m, cmdDelete(m.client, e.resource.Path)
			}
			m.mode = modeNormal
		}
		return m, nil

	case modeConfirmBulkDelete:
		newDlg, confirmed, done := m.confirm.Update(msg)
		m.confirm = newDlg
		if done {
			if confirmed {
				paths := m.selectedPaths()
				m.mode = modeNormal
				if len(paths) == 0 {
					return m, nil
				}
				m.pendingDelete = paths[1:]
				return m, cmdDelete(m.client, paths[0])
			}
			m.mode = modeNormal
		}
		return m, nil

	case modeInputNewDir:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			name := strings.TrimSpace(m.inputDlg.Value())
			m.mode = modeNormal
			if name == "" {
				return m, nil
			}
			return m, cmdMkdir(m.client, path.Join(m.path, name))
		}
		return m, nil

	case modeInputRename:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			newName := strings.TrimSpace(m.inputDlg.Value())
			m.mode = modeNormal
			e, ok := m.currentEntry()
			if newName == "" || !ok {
				return m, nil
			}
			from := e.resource.Path
			to := path.Join(parentPath(from), newName)
			return m, cmdRename(m.client, from, to)
		}
		return m, nil

	case modeInputUpload:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			localPath := strings.TrimSpace(m.inputDlg.Value())
			if localPath == "" {
				m.mode = modeNormal
				return m, nil
			}
			m.pendingUploadSrc = localPath
			m.pendingUploadIsURL = false
			suggested := path.Base(localPath)
			m.inputDlg = NewInputDialog(i18n.T("browser.upload_destination_name"), i18n.T("browser.enter_filename_on_disk_to"), suggested)
			m.inputDlg.SetValue(suggested)
			m.mode = modeInputUploadName
		}
		return m, nil

	case modeInputUploadName:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			m.pendingUploadSrc = ""
			return m, nil
		}
		if submitted {
			filename := strings.TrimSpace(m.inputDlg.Value())
			src := m.pendingUploadSrc
			isURL := m.pendingUploadIsURL
			m.pendingUploadSrc = ""
			m.mode = modeNormal
			if isURL {
				if filename == "" {
					return m, nil
				}
				// The server fetches the file itself and we wait for it, which
				// can take a while: show the spinner meanwhile.
				m.loading = true
				return m, tea.Batch(
					cmdUploadFromURL(m.client, src, path.Join(m.path, filename)),
					m.spinner.Tick,
				)
			}
			if filename == "" {
				filename = path.Base(src)
			}
			remotePath := path.Join(m.path, filename)
			m.progress = ProgressOverlay{Title: i18n.T("browser.uploading"), Filename: filename}
			m.mode = modeUpload
			return m, cmdStartUpload(m.client, src, remotePath)
		}
		return m, nil

	case modeInputUploadURL:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			remoteURL := strings.TrimSpace(m.inputDlg.Value())
			if remoteURL == "" {
				m.mode = modeNormal
				return m, nil
			}
			m.pendingUploadSrc = remoteURL
			m.pendingUploadIsURL = true
			suggested := path.Base(remoteURL)
			if suggested == "." || suggested == "/" {
				suggested = ""
			}
			m.inputDlg = NewInputDialog(i18n.T("browser.upload_url_destination_name"), i18n.T("browser.enter_filename_on_disk_to"), i18n.T("browser.filename"))
			m.inputDlg.SetValue(suggested)
			m.mode = modeInputUploadName
		}
		return m, nil

	case modeInputDownload:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			localPath := strings.TrimSpace(m.inputDlg.Value())
			m.mode = modeNormal
			e, ok := m.currentEntry()
			if localPath == "" || !ok {
				return m, nil
			}
			m.progress = ProgressOverlay{Title: i18n.T("browser.downloading"), Filename: e.resource.Name}
			m.mode = modeDownload
			return m, cmdStartDownload(m.client, e.resource.Path, localPath, e.resource.Name)
		}
		return m, nil

	case modeInputDownloadDir:
		newDlg, submitted, cancelled := m.inputDlg.Update(msg)
		m.inputDlg = newDlg
		if cancelled {
			m.mode = modeNormal
			return m, nil
		}
		if submitted {
			dir := strings.TrimSpace(m.inputDlg.Value())
			m.mode = modeNormal
			if dir == "" {
				return m, nil
			}
			files := m.selectedFiles()
			if len(files) == 0 {
				return m, nil
			}
			first := files[0]
			filename := path.Base(first)
			localPath := path.Join(dir, filename)
			m.progress = ProgressOverlay{Title: i18n.T("browser.downloading"), Filename: filename}
			m.mode = modeDownload
			m.pendingDownloads = files[1:]
			m.downloadDir = dir
			return m, cmdStartDownload(m.client, first, localPath, filename)
		}
		return m, nil

	case modeUpload, modeDownload:
		switch msg.String() {
		case "q", "ctrl+c":
			op := i18n.T("browser.op_upload")
			if m.mode == modeDownload {
				op = i18n.T("browser.op_download")
			}
			m.confirm = NewConfirmDialog(i18n.T("browser.quit_title"), i18n.F("browser.abort_in_progress_and_quit", op))
			m.mode = modeConfirmQuit
			return m, nil
		}
		if m.progress.Done {
			m.mode = modeNormal
			m.progress = ProgressOverlay{}
		}
		return m, nil

	case modeConfirmQuit:
		newDlg, confirmed, done := m.confirm.Update(msg)
		m.confirm = newDlg
		if done {
			if confirmed {
				return m, tea.Quit
			}
			// Cancelled — return to the active transfer mode
			if m.dlCh != nil {
				m.mode = modeDownload
			} else {
				m.mode = modeUpload
			}
		}
		return m, nil

	case modeShare:
		dlg, submitted, cancelled := m.shareDlg.Update(msg)
		m.shareDlg = dlg
		switch {
		case cancelled:
			m.mode = modeNormal
		case submitted:
			m.mode = modeNormal
			if e, ok := m.currentEntry(); ok {
				return m, cmdPublish(m.client, e.resource.Path, dlg.Settings(time.Now()))
			}
		}
		return m, nil

	case modePublicURL:
		switch msg.String() {
		case "c":
			if m.publicURL != "" {
				return m, cmdCopyToClipboard(m.publicURL)
			}
		case "o":
			if m.publicURL != "" {
				return m, cmdOpenBrowser(m.publicURL)
			}
		case "u":
			if e, ok := m.currentEntry(); ok {
				m.mode = modeNormal
				m.publicURL = ""
				return m, cmdUnpublish(m.client, e.resource.Path)
			}
		default:
			m.mode = modeNormal
			m.publicURL = ""
		}
		return m, nil

	case modeMetadata:
		m.mode = modeNormal
		return m, nil

	case modeFilter:
		switch msg.Type {
		case tea.KeyEsc:
			// Esc cancels filter entirely
			m.filter = ""
			m.filterInput.SetValue("")
			m.filterInput.Blur()
			m.mode = modeNormal
			m.cursor = 0
			return m, nil
		case tea.KeyEnter:
			// Confirm — keep filter active, return to navigable normal mode
			m.filter = strings.TrimSpace(m.filterInput.Value())
			m.filterInput.Blur()
			m.mode = modeNormal
			m.cursor = 0
			return m, nil
		default:
			var cmd tea.Cmd
			m.filterInput, cmd = m.filterInput.Update(msg)
			m.filter = m.filterInput.Value()
			m.cursor = 0
			return m, cmd
		}
	}

	// Esc in normal mode: clear filter first, then selection on second press
	if msg.String() == "esc" {
		if m.filter != "" {
			m.filter = ""
			m.filterInput.SetValue("")
			m.cursor = 0
			return m, nil
		}
		m.selected = nil
		return m, nil
	}

	// Clear load error on any key
	if m.err != nil {
		m.err = nil
		return m, nil
	}
	if m.loading {
		return m, nil
	}

	switch {
	case key.Matches(msg, m.keys.Quit):
		return m, tea.Quit

	case key.Matches(msg, m.keys.Up):
		if m.cursor > 0 {
			m.cursor--
		} else if m.offset > 0 && m.filter == "" {
			m.offset -= pageSize
			if m.offset < 0 {
				m.offset = 0
			}
			m.cursorAfterLoad = -1 // land on last item of previous page
			m.loading = true
			return m, m.reloadCmd()
		}

	case key.Matches(msg, m.keys.Down):
		if m.cursor < m.visibleCount()-1 {
			m.cursor++
		} else if m.filter == "" && m.offset+len(m.entries) < m.total {
			m.offset += pageSize
			m.cursor = 0
			m.loading = true
			return m, m.reloadCmd()
		}

	case key.Matches(msg, m.keys.Enter):
		if e, ok := m.currentEntry(); ok && e.isDir() {
			return m.openDir(e.resource.Path)
		}

	case key.Matches(msg, m.keys.Back):
		if parent := parentPath(m.path); parent != m.path {
			return m.openDir(parent)
		}

	case key.Matches(msg, m.keys.Sort):
		m.sort = nextSort(m.sort)
		m.offset = 0
		m.cursorAfterLoad = 0
		m.loading = true
		return m, m.reloadCmd()

	case key.Matches(msg, m.keys.Filter):
		m.filterInput.SetValue(m.filter)
		m.filterInput.Focus()
		m.filterInput.CursorEnd()
		m.mode = modeFilter
		return m, textinput.Blink

	case key.Matches(msg, m.keys.Refresh):
		m.filter = ""
		m.filterInput.SetValue("")
		m.loading = true
		return m, m.reloadCmd()

	case key.Matches(msg, m.keys.NewDir):
		m.inputDlg = NewInputDialog(i18n.T("browser.new_directory"), i18n.T("browser.enter_name_for_the_new"), i18n.T("browser.folder_name"))
		m.mode = modeInputNewDir

	case key.Matches(msg, m.keys.Rename):
		e, ok := m.currentEntry()
		if !ok {
			return m, nil
		}
		m.inputDlg = NewInputDialog(i18n.T("browser.rename_title"), "", i18n.T("browser.new_name"))
		m.inputDlg.SetValue(e.resource.Name)
		m.mode = modeInputRename

	case key.Matches(msg, m.keys.Select):
		e, ok := m.currentEntry()
		if !ok {
			return m, nil
		}
		if m.selected == nil {
			m.selected = make(map[string]bool)
		}
		p := e.resource.Path
		m.selected[p] = !m.selected[p]
		if !m.selected[p] {
			delete(m.selected, p)
		}
		if m.cursor < m.visibleCount()-1 {
			m.cursor++
		} else if m.filter == "" && m.offset+len(m.entries) < m.total {
			m.offset += pageSize
			m.cursorAfterLoad = 0
			m.loading = true
			return m, m.reloadCmd()
		}

	case key.Matches(msg, m.keys.SelectAll):
		// Select-all applies to the rows the user can actually see, so it
		// composes with the filter instead of silently grabbing hidden items.
		entries := m.visibleEntries()
		if len(entries) == 0 {
			return m, nil
		}
		if len(m.selected) == len(entries) {
			m.selected = nil
		} else {
			m.selected = make(map[string]bool, len(entries))
			for _, e := range entries {
				m.selected[e.resource.Path] = true
			}
		}

	case key.Matches(msg, m.keys.Delete):
		e, ok := m.currentEntry()
		if !ok {
			return m, nil
		}
		if len(m.selected) > 0 {
			m.confirm = NewConfirmDialog(i18n.T("browser.delete_title"), i18n.N("browser.delete_selected", len(m.selected)))
			m.mode = modeConfirmBulkDelete
		} else {
			m.confirm = NewConfirmDialog(i18n.T("browser.delete_title"), i18n.F("browser.delete_one", e.resource.Name))
			m.mode = modeConfirmDelete
		}

	case key.Matches(msg, m.keys.Upload):
		m.inputDlg = NewInputDialog(i18n.T("browser.upload_file"), i18n.T("browser.enter_the_local_path_of"), "/path/to/file")
		m.mode = modeInputUpload

	case key.Matches(msg, m.keys.UploadURL):
		m.inputDlg = NewInputDialog(i18n.T("browser.upload_from_url"), i18n.T("browser.enter_the_url_to_upload"), "https://")
		m.mode = modeInputUploadURL

	case key.Matches(msg, m.keys.Download):
		if len(m.selected) > 0 {
			m.inputDlg = NewInputDialog(i18n.T("browser.download_selected"), i18n.T("browser.enter_local_destination_directory"), "./")
			m.inputDlg.SetValue("./")
			m.mode = modeInputDownloadDir
		} else {
			e, ok := m.currentEntry()
			if !ok || e.isDir() {
				return m, nil
			}
			defaultPath := "./" + e.resource.Name
			m.inputDlg = NewInputDialog(i18n.T("browser.download_file"), i18n.T("browser.enter_local_destination_path"), defaultPath)
			m.inputDlg.SetValue(defaultPath)
			m.mode = modeInputDownload
		}

	case key.Matches(msg, m.keys.Meta):
		if _, ok := m.currentEntry(); ok {
			m.mode = modeMetadata
		}

	case key.Matches(msg, m.keys.Publish):
		e, ok := m.currentEntry()
		if !ok {
			return m, nil
		}
		if e.resource.PublicURL != "" {
			m.publicURL = e.resource.PublicURL
			m.linkProtection = ""
			m.mode = modePublicURL
			return m, nil
		}
		m.shareDlg = NewShareDialog(e.resource.Name)
		m.mode = modeShare
		return m, nil

	case key.Matches(msg, m.keys.CopyURL):
		e, ok := m.currentEntry()
		if !ok {
			return m, nil
		}
		url := e.resource.PublicURL
		if url == "" {
			return m.showMessage(iconErr+i18n.T("browser.no_public_url_press_p"), true), nil
		}
		return m, cmdCopyToClipboard(url)
	}

	return m, nil
}
