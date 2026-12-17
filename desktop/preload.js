// The only bridge between the window and the main process.
const { contextBridge, ipcRenderer } = require('electron');

// The page can call only these three functions, as window.azcost.api(...) and so on. Each
// sends a message to main.js and returns a promise of the answer.
contextBridge.exposeInMainWorld('azcost', {
  // Sends a request to the engine.
  api: (method, path, body) => ipcRenderer.invoke('api', { method, path, body }),
  // Opens an Azure portal page in the normal browser.
  openPortal: (url) => ipcRenderer.invoke('open-portal', url),
  // Asks where to save a CSV file, and saves it.
  saveCsv: (name, csv) => ipcRenderer.invoke('save-csv', { name, csv }),
});
