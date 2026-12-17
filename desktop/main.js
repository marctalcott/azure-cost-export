// The Electron main process. It starts the azcost engine (`azcost serve`), which does
// all the Azure and database work, and passes the window's requests to it. The window
// never talks to the network itself.
const { app, BrowserWindow, ipcMain, shell, dialog } = require('electron');
const { spawn } = require('node:child_process');
const fs = require('node:fs');
const path = require('node:path');
const readline = require('node:readline');

// AZCOST_USER_DATA keeps the app's settings and data in another folder, such as for a
// test run that must not touch the real ones.
if (process.env.AZCOST_USER_DATA) app.setPath('userData', process.env.AZCOST_USER_DATA);

let win = null;
let enginePromise = null;
let engineProc = null;

// engineBinary finds the azcost program: AZCOST_BIN if set, the copy inside the installed
// app, or desktop/bin when run with npm start.
function engineBinary() {
  if (process.env.AZCOST_BIN) return process.env.AZCOST_BIN;
  const name = process.platform === 'win32' ? 'azcost.exe' : 'azcost';
  return app.isPackaged ? path.join(process.resourcesPath, name) : path.join(__dirname, 'bin', name);
}

// startEngine runs `azcost serve` and resolves with the port and token it prints.
function startEngine() {
  return new Promise((resolve, reject) => {
    const bin = engineBinary();
    if (!fs.existsSync(bin)) {
      reject(new Error(`The azcost engine was not found at ${bin}. Run "npm run build:engine" first.`));
      return;
    }
    const workdir = path.join(app.getPath('userData'), 'workspace');
    const proc = spawn(bin, ['serve', '-workdir', workdir, '-watch-stdin'], { stdio: ['pipe', 'pipe', 'pipe'] });
    engineProc = proc;
    const log = fs.createWriteStream(path.join(app.getPath('userData'), 'engine.log'), { flags: 'a' });
    proc.stderr.pipe(log);
    let ready = false;
    readline.createInterface({ input: proc.stdout }).once('line', (line) => {
      try {
        const { port, token } = JSON.parse(line);
        ready = true;
        resolve({ port, token });
      } catch {
        reject(new Error(`The engine started unexpectedly: ${line}`));
      }
    });
    proc.once('error', reject);
    proc.once('exit', (code) => {
      enginePromise = null;
      engineProc = null;
      if (!ready) {
        reject(new Error(`The engine stopped (exit code ${code}). Details are in ${path.join(app.getPath('userData'), 'engine.log')}.`));
      }
    });
  });
}

// engine returns the running engine's port and token, starting it the first time. If it
// has stopped, the next call starts it again.
function engine() {
  if (!enginePromise) enginePromise = startEngine();
  return enginePromise;
}

// Electron has two sides: this main process, which can use files and programs, and the
// window (renderer), which is a web page and cannot. The window sends messages, and each
// ipcMain.handle answers one kind. 'api' passes a request on to the engine and returns its
// answer.
ipcMain.handle('api', async (_event, req) => {
  const { method = 'GET', path: p, body } = req || {};
  if (typeof p !== 'string' || !p.startsWith('/api/')) {
    return { ok: false, status: 400, data: { error: 'Bad request path.' } };
  }
  try {
    const { port, token } = await engine();
    const res = await fetch(`http://127.0.0.1:${port}${p}`, {
      method,
      headers: { 'X-Token': token, 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const text = await res.text();
    let data;
    try {
      data = JSON.parse(text);
    } catch {
      data = { error: text };
    }
    return { ok: res.ok, status: res.status, data };
  } catch (err) {
    return { ok: false, status: 0, data: { error: err.message } };
  }
});

// 'open-portal' opens a link in the normal browser, only if it is an Azure portal page.
ipcMain.handle('open-portal', (_event, url) => {
  if (typeof url === 'string' && url.startsWith('https://portal.azure.com/')) shell.openExternal(url);
});

// 'save-csv' asks where to save, then writes the file. It returns false if cancelled.
ipcMain.handle('save-csv', async (_event, { name, csv }) => {
  const r = await dialog.showSaveDialog(win, { defaultPath: name, filters: [{ name: 'CSV', extensions: ['csv'] }] });
  if (r.canceled || !r.filePath) return false;
  fs.writeFileSync(r.filePath, csv);
  return true;
});

// createWindow opens the app's window. Its page is kept apart from Node.js and the
// computer's files, and cannot leave the app's own page or open other windows.
function createWindow() {
  const screenshots = process.env.AZCOST_SCREENSHOTS;
  win = new BrowserWindow({
    width: 1360,
    height: 900,
    minWidth: 1000,
    minHeight: 680,
    title: 'Azure Cost Explorer',
    show: !screenshots,
    backgroundColor: '#f9f9f9',
    webPreferences: {
      preload: path.join(__dirname, 'preload.js'),
      contextIsolation: true,
      sandbox: true,
      nodeIntegration: false,
    },
  });
  // The window shows only the app's own page.
  win.webContents.on('will-navigate', (e) => e.preventDefault());
  win.webContents.setWindowOpenHandler(() => ({ action: 'deny' }));
  win.loadFile(path.join(__dirname, 'renderer', 'index.html'));
  if (screenshots) captureScreens(screenshots);
}

// captureScreens saves a PNG of each view, for checking the layout without a person at
// the screen: AZCOST_SCREENSHOTS=dir, AZCOST_SCREENSHOT_VIEWS=overview,rightsizing,...
function captureScreens(dir) {
  const views = (process.env.AZCOST_SCREENSHOT_VIEWS || 'overview,rightsizing,idle,commitments,advisor').split(',');
  // wait pauses for ms milliseconds.
  const wait = (ms) => new Promise((r) => setTimeout(r, ms));
  win.webContents.once('did-finish-load', async () => {
    fs.mkdirSync(dir, { recursive: true });
    for (let i = 0; i < 100 && !(await win.webContents.executeJavaScript('!!window.__ready')); i++) await wait(100);
    for (const v of views) {
      await win.webContents.executeJavaScript(`window.__show(${JSON.stringify(v)})`);
      for (let i = 0; i < 100 && (await win.webContents.executeJavaScript('!!window.__busy')); i++) await wait(100);
      await wait(400);
      const img = await win.webContents.capturePage();
      fs.writeFileSync(path.join(dir, `${v}.png`), img.toPNG());
    }
    app.quit();
  });
}

// Runs once Electron has started. 'activate' is a click on the Mac Dock icon.
app.whenReady().then(() => {
  createWindow();
  app.on('activate', () => {
    if (BrowserWindow.getAllWindows().length === 0) createWindow();
  });
});

// Closing the window quits the app, which also stops any load in progress.
app.on('window-all-closed', () => app.quit());

// Closing the engine's input tells it to stop; it finishes its current write first.
app.on('will-quit', () => {
  if (engineProc) {
    engineProc.stdin.end();
    const p = engineProc;
    setTimeout(() => p.exitCode === null && p.kill(), 5000).unref();
  }
});
