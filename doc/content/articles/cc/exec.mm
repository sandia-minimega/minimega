# get a directory listing of the client's root
cc exec ls /

# wait for the responses: clients check in every five seconds
shell sleep 10

# list all commands and show how many clients responded
cc commands

# print the response of command 1
cc responses 1
