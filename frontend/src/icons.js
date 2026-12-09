// One consistent line-icon set: 24px grid, 1.75 stroke, round caps.
const FILE = 'M14 3H7.5A1.5 1.5 0 0 0 6 4.5v15A1.5 1.5 0 0 0 7.5 21h9a1.5 1.5 0 0 0 1.5-1.5V7z M14 3v4h4';
const FOLDER = 'M3 7.5A1.5 1.5 0 0 1 4.5 6H9l2 2h8.5A1.5 1.5 0 0 1 21 9.5v8A1.5 1.5 0 0 1 19.5 19h-15A1.5 1.5 0 0 1 3 17.5z';

const P = {
  folder: FOLDER,
  folderOpen: 'M3 17.5v-10A1.5 1.5 0 0 1 4.5 6H9l2 2h7.5A1.5 1.5 0 0 1 20 9.5V11 M3 17.5 5.2 12A1.5 1.5 0 0 1 6.6 11h13.9a1 1 0 0 1 .95 1.3l-1.8 5.6a1.5 1.5 0 0 1-1.43 1.1H4.5A1.5 1.5 0 0 1 3 17.5z',
  folderPlus: FOLDER + ' M12 11v5 M9.5 13.5h5',
  file: FILE,
  fileCode: FILE + ' M10.5 12 8.5 14l2 2 M13.5 12l2 2-2 2',
  fileImage: FILE + ' M6.5 19.5l4-4 2.5 2.5 1.5-1.5 3 3 M10 11.5h.01',
  fileArchive: FILE + ' M11 5h1 M11 9h1 M12 7h1 M12 11h1 M11 13.5h2v3h-2z',
  fileText: FILE + ' M9 12h6 M9 15h6 M9 18h3',
  fileMedia: FILE + ' M10.5 11.5v5l4-2.5z',
  server: 'M4 5.5A1.5 1.5 0 0 1 5.5 4h13A1.5 1.5 0 0 1 20 5.5v4a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 9.5z M4 14.5A1.5 1.5 0 0 1 5.5 13h13a1.5 1.5 0 0 1 1.5 1.5v4a1.5 1.5 0 0 1-1.5 1.5h-13A1.5 1.5 0 0 1 4 18.5z M7.5 7.5h.01 M7.5 16.5h.01',
  chevron: 'M9.5 6l6 6-6 6',
  chevronUp: 'M6 15l6-6 6 6',
  chevronDown: 'M6 9l6 6 6-6',
  up: 'M12 19V5 M6 11l6-6 6 6',
  parent: 'M9 14 4 9l5-5 M4 9h10.5A5.5 5.5 0 0 1 20 14.5V20',
  home: 'M4 10.5 12 4l8 6.5V19a1 1 0 0 1-1 1h-4.5v-5.5h-5V20H5a1 1 0 0 1-1-1z',
  refresh: 'M20 11a8 8 0 0 0-14.5-4.5L4 8 M4 4v4h4 M4 13a8 8 0 0 0 14.5 4.5L20 16 M20 20v-4h-4',
  upload: 'M12 15V4 M7.5 8.5 12 4l4.5 4.5 M4 15v3.5A1.5 1.5 0 0 0 5.5 20h13a1.5 1.5 0 0 0 1.5-1.5V15',
  download: 'M12 4v11 M7.5 10.5 12 15l4.5-4.5 M4 15v3.5A1.5 1.5 0 0 0 5.5 20h13a1.5 1.5 0 0 0 1.5-1.5V15',
  edit: 'M15.5 5.5l3 3L8 19H5v-3z M13.5 7.5l3 3',
  trash: 'M4 7h16 M9.5 7V4.5h5V7 M6 7l1 12.5A1.5 1.5 0 0 0 8.5 21h7a1.5 1.5 0 0 0 1.5-1.5L18 7 M10 11v6 M14 11v6',
  settings: 'M4 7h9 M17 7h3 M4 17h3 M11 17h9 M15 5a2 2 0 1 1 0 4 2 2 0 0 1 0-4z M9 15a2 2 0 1 1 0 4 2 2 0 0 1 0-4z',
  import: 'M12 3v9 M8.5 8.5 12 12l3.5-3.5 M4 13.5h4l1.5 2.5h5l1.5-2.5h4 M4 13.5V19a1 1 0 0 0 1 1h14a1 1 0 0 0 1-1v-5.5',
  plus: 'M12 5v14 M5 12h14',
  search: 'M11 5a6 6 0 1 1 0 12 6 6 0 0 1 0-12z M20 20l-4.5-4.5',
  link: 'M10 14a4 4 0 0 0 5.66 0l3-3a4 4 0 0 0-5.66-5.66l-1 1 M14 10a4 4 0 0 0-5.66 0l-3 3a4 4 0 0 0 5.66 5.66l1-1',
  close: 'M6 6l12 12 M18 6 6 18',
  external: 'M14 4h6v6 M20 4l-9 9 M18 14v4.5A1.5 1.5 0 0 1 16.5 20h-11A1.5 1.5 0 0 1 4 18.5v-11A1.5 1.5 0 0 1 5.5 6H10',
  sync: 'M4 8h14 M14 4l4 4-4 4 M20 16H6 M10 12l-4 4 4 4',
  check: 'M5 12.5l4.5 4.5L19 7.5',
  history: 'M4 12a8 8 0 1 0 2.4-5.7 M4 4.5v4h4 M12 8v4.5l3 2',
};

export function icon(name, cls = '') {
  const d = P[name] || P.file;
  return `<svg class="ic ${cls}" viewBox="0 0 24 24" aria-hidden="true"><path d="${d}"/></svg>`;
}

export function fileIconName(e) {
  if (e.isDir) return 'folder';
  const ext = e.name.includes('.') ? e.name.split('.').pop().toLowerCase() : '';
  if (['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'avif', 'ico', 'bmp', 'tiff'].includes(ext)) return 'fileImage';
  if (['zip', 'gz', 'tar', 'rar', '7z', 'tgz', 'bz2', 'xz'].includes(ext)) return 'fileArchive';
  if (['php', 'js', 'mjs', 'ts', 'jsx', 'tsx', 'css', 'scss', 'less', 'html', 'htm', 'twig', 'json', 'xml', 'yml', 'yaml', 'py', 'sh', 'sql', 'htaccess', 'vue', 'go', 'rb'].includes(ext) || e.name === '.htaccess') return 'fileCode';
  if (['mp4', 'mov', 'webm', 'mp3', 'wav', 'ogg', 'm4a', 'avi'].includes(ext)) return 'fileMedia';
  if (['pdf', 'txt', 'md', 'doc', 'docx', 'csv', 'log', 'ini', 'conf', 'env'].includes(ext)) return 'fileText';
  return 'file';
}
