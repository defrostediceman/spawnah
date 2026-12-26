# bash completion for spawnah; made by: spawnah completion bash
_spawnah() {
    local cur prev words cword
    # Words as typed, with NAME:PATH and KEY=VALUE kept whole.
    if declare -F _get_comp_words_by_ref >/dev/null; then
        _get_comp_words_by_ref -n := cur prev words cword
    else
        words=("${COMP_WORDS[@]}") cword=$COMP_CWORD
        cur=${words[cword]} prev=${words[cword-1]}
    fi
    local flags= values= fileflags= subs= files=
    if ((cword == 1)); then
        mapfile -t COMPREPLY < <(compgen -W "plan up refresh down destroy start stop restart status ps top cp config export convert inspect stats exec logs images image rmi import api check update completion version help" -- "$cur")
        return
    fi
    case ${words[1]} in
    plan) flags="-f -v -l -e --json --replace" values="-f -l -e --replace" fileflags="-f" ;;
    up) flags="-f -v -l -e --replace -y" values="-f -l -e --replace" fileflags="-f" ;;
    refresh) flags="-f -v -l -e -y" values="-f -l -e" fileflags="-f" ;;
    down) flags="-f -v -l -e" values="-f -l -e" fileflags="-f" ;;
    destroy) flags="-f -v -l -e -y" values="-f -l -e" fileflags="-f" ;;
    start) flags="-f -v" values="-f" fileflags="-f" ;;
    stop) flags="-f -v --until-boot" values="-f" fileflags="-f" ;;
    restart) flags="-f -v" values="-f" fileflags="-f" ;;
    status) flags="-f -v -l -e --json --check" values="-f -l -e" fileflags="-f" ;;
    ps) flags="-f -v -l -e --json" values="-f -l -e" fileflags="-f" ;;
    top) flags="-f -v -l -e --json" values="-f -l -e" fileflags="-f" ;;
    cp) flags="-f -v" values="-f" fileflags="-f" files="1" ;;
    config) flags="-f" values="-f" fileflags="-f" ;;
    export) flags="-f -l -e -o --arch --base-dir --replace" values="-f -l -e -o --arch --base-dir" fileflags="-f" ;;
    convert) flags="--project" values="--project" files="1" ;;
    inspect) flags="-f -v --format" values="-f --format" fileflags="-f" ;;
    stats) flags="-f -v -l -e --json --no-stream" values="-f -l -e" fileflags="-f" ;;
    exec) flags="-f -v -u -i -t --console --escape" values="-f -u --escape" fileflags="-f" ;;
    logs) flags="-f -v --follow -F -n --tail --since -t --timestamps" values="-f -n --tail --since" fileflags="-f" ;;
    images) subs="prune rm" ;;
    image) subs="ls rm prune" ;;
    import) flags="--digest --size --json" values="--digest --size" files="1" ;;
    api) subs="enable disable" ;;
    update) flags="--tag" values="--tag" ;;
    completion) subs="bash zsh fish" ;;
    esac
    if [[ " $values " == *" $prev "* ]]; then
        if [[ " $fileflags " == *" $prev "* ]]; then
            compopt -o filenames
            mapfile -t COMPREPLY < <(compgen -f -- "$cur")
        fi
        return
    fi
    if [[ $cur == -* ]]; then
        mapfile -t COMPREPLY < <(compgen -W "$flags" -- "$cur")
    elif [[ -n $subs ]] && ((cword == 2)); then
        mapfile -t COMPREPLY < <(compgen -W "$subs" -- "$cur")
    elif [[ -n $files ]]; then
        compopt -o filenames
        mapfile -t COMPREPLY < <(compgen -f -- "$cur")
    fi
}
complete -F _spawnah spawnah
