#!/bin/zsh
# День 3 одной цепочкой: ждет конца извлечения, затем пересказ, судья по
# оригиналу, перевод и судья по переводу. Каждая команда пропускает готовое,
# поэтому цепочку можно перезапускать.
#   nohup caffeinate -is ./day3.sh >> data/day3.log 2>&1 & echo $! > data/day3.pid
set -e
cd ${0:A:h}
RUN=${RUN:-"qwen3-embedding:0.6b@0.93"}
while [[ -f data/extract.pid ]] && kill -0 $(<data/extract.pid) 2>/dev/null; do sleep 60; done
echo "== summarize $(date)"; ./data/summarize -run $RUN
echo "== judge $(date)";     ./data/judge
echo "== translate $(date)"; ./data/translate
echo "== judge $(date)";     ./data/judge
echo "== done $(date)"
