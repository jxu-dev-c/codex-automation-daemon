// CadDaemon: a stable app-bundle launcher for `cad daemon`.
//
// macOS attributes privacy permissions (Full Disk Access, Automation, …) to
// the process launchd started, and children inherit that attribution. A
// plain, ad-hoc signed CLI binary changes identity on every rebuild and
// cannot hold Automation grants reliably, so launchd starts this bundle,
// which runs the real daemon as a child and forwards signals to it.
import Foundation

let args = CommandLine.arguments
guard args.count >= 2 else {
    FileHandle.standardError.write("usage: CadDaemon <program> [args...]\n".data(using: .utf8)!)
    exit(64)
}

let child = Process()
child.executableURL = URL(fileURLWithPath: args[1])
child.arguments = Array(args.dropFirst(2))

var sources: [DispatchSourceSignal] = []
for sig in [SIGTERM, SIGINT, SIGHUP] {
    signal(sig, SIG_IGN)
    let src = DispatchSource.makeSignalSource(signal: sig, queue: .main)
    src.setEventHandler { if child.isRunning { kill(child.processIdentifier, sig) } }
    src.resume()
    sources.append(src)
}

child.terminationHandler = { p in
    exit(p.terminationReason == .exit ? p.terminationStatus : 128 + p.terminationStatus)
}

do {
    try child.run()
} catch {
    FileHandle.standardError.write("CadDaemon: cannot start \(args[1]): \(error)\n".data(using: .utf8)!)
    exit(70)
}
dispatchMain()
