Your task is to make a TUI tool in go using charmbracelet/bubbletea, that:
1. parses a crush.db produced by charmbracelet/crush
2. makes a searchable index of conversations by :
    a. the message text
    b. the files written/edited (maybe also reading but with a lesser score - the models read a lot of files)
3. for making it semantically searchable, initally we will use fts5 with a porter stemmer and trigram tokenizer.
