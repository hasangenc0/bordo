---
name: data-work
description: Fetch data from APIs, files or the web and analyse or transform it - CSV/JSON processing, scraping, statistics, charts, reports. Use for requests like "pull the data and tell me", "analyse this", "make a chart", "scrape".
---

# Data work

1. **Look at the source first.** For a URL or API, `http_fetch` it (headers, a sample of the body) before writing a parser. For a file, `read` the first lines or `bash` with `head`. Learn the real shape; never assume it.
2. **Do the heavy lifting in code.** Write a script in the workspace (`write`) and run it with `bash` (Python 3 is available; install what you need with pip). Keep raw downloads in `data/`, scripts in `scripts/`, results in `out/`, so later steps can reuse them.
3. **Respect the source.** Check robots.txt and terms for scraping, use the documented API when there is one, rate-limit yourself, cache downloads. Do not send credentials to any site other than the one they belong to.
4. **Validate.** Count rows before and after each step, look for nulls and duplicates, spot-check a few records against the source. State the sample size and any filtering that changes the answer.
5. **Present.** Lead with the finding. Give the key numbers in a small table. For charts, save a PNG under `out/` with matplotlib and tell the user the path; explain what to look at. Say what the data cannot tell.
6. **Leave it reproducible:** note the exact command that regenerates the result.
