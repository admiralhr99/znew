# znew
This project contains refactored code originally developed by https://github.com/tomnomnom/anew. The refactoring enhances performance and adds new features, making the code suitable for handling large files.

## Features

- Efficient memory usage: lines are remembered by a 128-bit hash, not their bytes (~45% less RAM than storing strings; 8M unique lines take ~520 MB instead of ~950 MB), duplicate lines cost no allocations, buffers grow only for long lines (up to 16 MB)
- Fast: buffered stdout and file writes, flushed whenever the input goes idle, so `tail -f | znew` still streams
- Safe appends: adds a missing trailing newline before appending, refuses to append if the existing file can't be read fully
- Survives `| head` and Ctrl+C: new lines are still saved to the file
- Case-insensitive mode for hostnames and subdomains (`-i`)
- File locking (`-l`) so parallel jobs appending to the same file never duplicate or interleave lines
- Non-zero exit status on errors

## Usage

```
znew [-q] [-d] [-i] [-l] [file]

  -q    quiet mode (no output at all)
  -d    don't append anything to the file, just print the new lines to stdout
  -i    case-insensitive comparison (output keeps the original case)
  -l    lock the file while reading and appending (Linux/macOS/BSD)
```

```bash
subfinder -d target.com -silent | znew subs.txt | httpx -silent
cat new_urls.txt | znew -d urls.txt      # preview what's new without touching urls.txt
cat hosts.txt | znew -i -q hosts_all.txt # merge silently, ignoring case

# several recon jobs feeding one file at the same time
subfinder -d a.com -silent | znew -l -q all_subs.txt &
amass enum -passive -d a.com | znew -l -q all_subs.txt &
```

Differences from anew: leading/trailing whitespace is always trimmed and blank lines are ignored, so anew's `-t` flag isn't needed (drop it when switching).

Flags must come before the file name: `znew -d subs.txt`, not `znew subs.txt -d`. Anything after the file name is rejected with exit status 2 instead of being silently ignored (which would have turned a dry run into a real append).


## Installation

### From Source Code

1. Clone the repository to your local machine:

    ```bash
    git clone https://github.com/admiralhr99/znew.git 
    ```

2. Navigate to the project directory:

    ```bash
    cd znew
    ```

3. Build the project:

    ```bash
    go build
    ```

### Using `go install`

Alternatively, you can install the package directly using `go install`:

1. Run the following command to install the package:

    ```bash
    go install github.com/admiralhr99/znew@latest
    ```


This will install the executable in your `$GOPATH/bin` directory. Make sure this directory is in your system's `PATH` environment variable to run the executable from any location.

