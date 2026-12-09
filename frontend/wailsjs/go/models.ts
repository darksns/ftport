export namespace core {
	
	export class DiffLine {
	    k: string;
	    t: string;
	
	    static createFrom(source: any = {}) {
	        return new DiffLine(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.k = source["k"];
	        this.t = source["t"];
	    }
	}
	export class EditSession {
	    id: string;
	    siteId: string;
	    siteName: string;
	    remote: string;
	    local: string;
	    // Go type: time
	    opened: any;
	    // Go type: time
	    lastUpload?: any;
	    uploads: number;
	    state: string;
	    keep?: boolean;
	    error?: string;
	
	    static createFrom(source: any = {}) {
	        return new EditSession(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.siteId = source["siteId"];
	        this.siteName = source["siteName"];
	        this.remote = source["remote"];
	        this.local = source["local"];
	        this.opened = this.convertValues(source["opened"], null);
	        this.lastUpload = this.convertValues(source["lastUpload"], null);
	        this.uploads = source["uploads"];
	        this.state = source["state"];
	        this.keep = source["keep"];
	        this.error = source["error"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class Entry {
	    name: string;
	    path: string;
	    isDir: boolean;
	    isLink?: boolean;
	    size: number;
	    // Go type: time
	    modTime: any;
	    mode?: string;
	
	    static createFrom(source: any = {}) {
	        return new Entry(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.path = source["path"];
	        this.isDir = source["isDir"];
	        this.isLink = source["isLink"];
	        this.size = source["size"];
	        this.modTime = this.convertValues(source["modTime"], null);
	        this.mode = source["mode"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class HistoryFile {
	    path: string;
	    action: string;
	
	    static createFrom(source: any = {}) {
	        return new HistoryFile(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.action = source["action"];
	    }
	}
	export class HistoryCommit {
	    rev: string;
	    // Go type: time
	    time: any;
	    event: string;
	    label: string;
	    summary: string;
	    files: HistoryFile[];
	    more?: number;
	
	    static createFrom(source: any = {}) {
	        return new HistoryCommit(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.rev = source["rev"];
	        this.time = this.convertValues(source["time"], null);
	        this.event = source["event"];
	        this.label = source["label"];
	        this.summary = source["summary"];
	        this.files = this.convertValues(source["files"], HistoryFile);
	        this.more = source["more"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class HistoryDiffResult {
	    path: string;
	    rev: string;
	    prev?: string;
	    binary?: boolean;
	    added: number;
	    removed: number;
	    lines: DiffLine[];
	    truncated?: boolean;
	
	    static createFrom(source: any = {}) {
	        return new HistoryDiffResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.rev = source["rev"];
	        this.prev = source["prev"];
	        this.binary = source["binary"];
	        this.added = source["added"];
	        this.removed = source["removed"];
	        this.lines = this.convertValues(source["lines"], DiffLine);
	        this.truncated = source["truncated"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	
	export class ImportResult {
	    source: string;
	    added: number;
	    updated: number;
	    skipped?: string[];
	    withPassword: number;
	    missingPassword: number;
	
	    static createFrom(source: any = {}) {
	        return new ImportResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.source = source["source"];
	        this.added = source["added"];
	        this.updated = source["updated"];
	        this.skipped = source["skipped"];
	        this.withPassword = source["withPassword"];
	        this.missingPassword = source["missingPassword"];
	    }
	}
	export class Item {
	    action: string;
	    rel: string;
	    local: string;
	    remote: string;
	    size: number;
	    reason?: string;
	
	    static createFrom(source: any = {}) {
	        return new Item(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.action = source["action"];
	        this.rel = source["rel"];
	        this.local = source["local"];
	        this.remote = source["remote"];
	        this.size = source["size"];
	        this.reason = source["reason"];
	    }
	}
	export class Job {
	    id: string;
	    siteId: string;
	    siteName: string;
	    direction: string;
	    policy?: string;
	    delete?: boolean;
	    exclude?: string[];
	    local: string;
	    remote: string;
	    status: string;
	    bytes: number;
	    total: number;
	    files: number;
	    totalFiles: number;
	    current?: string;
	    error?: string;
	    // Go type: time
	    created: any;
	    // Go type: time
	    finished?: any;
	
	    static createFrom(source: any = {}) {
	        return new Job(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.siteId = source["siteId"];
	        this.siteName = source["siteName"];
	        this.direction = source["direction"];
	        this.policy = source["policy"];
	        this.delete = source["delete"];
	        this.exclude = source["exclude"];
	        this.local = source["local"];
	        this.remote = source["remote"];
	        this.status = source["status"];
	        this.bytes = source["bytes"];
	        this.total = source["total"];
	        this.files = source["files"];
	        this.totalFiles = source["totalFiles"];
	        this.current = source["current"];
	        this.error = source["error"];
	        this.created = this.convertValues(source["created"], null);
	        this.finished = this.convertValues(source["finished"], null);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class Settings {
	    editorApp: string;
	    workers: number;
	    downloadDir: string;
	    showHidden: boolean;
	    atomicUploads: boolean;
	    history: boolean;
	    historyMaxMB: number;
	    historyExclude: string[];
	
	    static createFrom(source: any = {}) {
	        return new Settings(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.editorApp = source["editorApp"];
	        this.workers = source["workers"];
	        this.downloadDir = source["downloadDir"];
	        this.showHidden = source["showHidden"];
	        this.atomicUploads = source["atomicUploads"];
	        this.history = source["history"];
	        this.historyMaxMB = source["historyMaxMB"];
	        this.historyExclude = source["historyExclude"];
	    }
	}
	export class Site {
	    id: string;
	    name: string;
	    folder?: string;
	    protocol: string;
	    host: string;
	    port?: number;
	    user?: string;
	    auth?: string;
	    keyFile?: string;
	    remotePath?: string;
	    localPath?: string;
	    notes?: string;
	    readOnly?: boolean;
	    noDelete?: boolean;
	    insecureTLS?: boolean;
	    trustedCert?: string;
	    disableEPSV?: boolean;
	    trustedHostKey?: string;
	    importedFrom?: string;
	    backupAsked?: boolean;
	    noHistory?: boolean;
	
	    static createFrom(source: any = {}) {
	        return new Site(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.name = source["name"];
	        this.folder = source["folder"];
	        this.protocol = source["protocol"];
	        this.host = source["host"];
	        this.port = source["port"];
	        this.user = source["user"];
	        this.auth = source["auth"];
	        this.keyFile = source["keyFile"];
	        this.remotePath = source["remotePath"];
	        this.localPath = source["localPath"];
	        this.notes = source["notes"];
	        this.readOnly = source["readOnly"];
	        this.noDelete = source["noDelete"];
	        this.insecureTLS = source["insecureTLS"];
	        this.trustedCert = source["trustedCert"];
	        this.disableEPSV = source["disableEPSV"];
	        this.trustedHostKey = source["trustedHostKey"];
	        this.importedFrom = source["importedFrom"];
	        this.backupAsked = source["backupAsked"];
	        this.noHistory = source["noHistory"];
	    }
	}
	export class SyncSummary {
	    transfers: number;
	    bytes: number;
	    deletes: number;
	    mkdirs: number;
	    items: Item[];
	
	    static createFrom(source: any = {}) {
	        return new SyncSummary(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.transfers = source["transfers"];
	        this.bytes = source["bytes"];
	        this.deletes = source["deletes"];
	        this.mkdirs = source["mkdirs"];
	        this.items = this.convertValues(source["items"], Item);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class Version {
	    rev: string;
	    // Go type: time
	    time: any;
	    event: string;
	    label: string;
	    summary: string;
	    path: string;
	    size: number;
	    deleted?: boolean;
	
	    static createFrom(source: any = {}) {
	        return new Version(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.rev = source["rev"];
	        this.time = this.convertValues(source["time"], null);
	        this.event = source["event"];
	        this.label = source["label"];
	        this.summary = source["summary"];
	        this.path = source["path"];
	        this.size = source["size"];
	        this.deleted = source["deleted"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}

}

export namespace main {
	
	export class SiteView {
	    id: string;
	    name: string;
	    folder?: string;
	    protocol: string;
	    host: string;
	    port?: number;
	    user?: string;
	    auth?: string;
	    keyFile?: string;
	    remotePath?: string;
	    localPath?: string;
	    notes?: string;
	    readOnly?: boolean;
	    noDelete?: boolean;
	    insecureTLS?: boolean;
	    trustedCert?: string;
	    disableEPSV?: boolean;
	    trustedHostKey?: string;
	    importedFrom?: string;
	    backupAsked?: boolean;
	    noHistory?: boolean;
	    path: string;
	    hasPassword: boolean;
	
	    static createFrom(source: any = {}) {
	        return new SiteView(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.name = source["name"];
	        this.folder = source["folder"];
	        this.protocol = source["protocol"];
	        this.host = source["host"];
	        this.port = source["port"];
	        this.user = source["user"];
	        this.auth = source["auth"];
	        this.keyFile = source["keyFile"];
	        this.remotePath = source["remotePath"];
	        this.localPath = source["localPath"];
	        this.notes = source["notes"];
	        this.readOnly = source["readOnly"];
	        this.noDelete = source["noDelete"];
	        this.insecureTLS = source["insecureTLS"];
	        this.trustedCert = source["trustedCert"];
	        this.disableEPSV = source["disableEPSV"];
	        this.trustedHostKey = source["trustedHostKey"];
	        this.importedFrom = source["importedFrom"];
	        this.backupAsked = source["backupAsked"];
	        this.noHistory = source["noHistory"];
	        this.path = source["path"];
	        this.hasPassword = source["hasPassword"];
	    }
	}
	export class StoreView {
	    folders: string[];
	    sites: SiteView[];
	
	    static createFrom(source: any = {}) {
	        return new StoreView(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.folders = source["folders"];
	        this.sites = this.convertValues(source["sites"], SiteView);
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class SyncRequest {
	    siteId: string;
	    local: string;
	    remote: string;
	    direction: string;
	    delete: boolean;
	    exclude: string[];
	
	    static createFrom(source: any = {}) {
	        return new SyncRequest(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.siteId = source["siteId"];
	        this.local = source["local"];
	        this.remote = source["remote"];
	        this.direction = source["direction"];
	        this.delete = source["delete"];
	        this.exclude = source["exclude"];
	    }
	}

}

