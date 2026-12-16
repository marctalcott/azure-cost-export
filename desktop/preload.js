// The only bridge between the window and the main process.
const { contextBridge, ipcRenderer } = require('electron');

contextBridge.exposeInMainWorld('azcost', {
  api: (method, path, body) => ipcRenderer.invoke('api', { method, path, body }),
  openPortal: (url) => ipcRenderer.invoke('open-portal', url),
  saveCsv: (name, csv) => ipcRenderer.invoke('save-csv', { name, csv }),
});
