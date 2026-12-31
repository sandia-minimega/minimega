# group the next commands under the prefix "inventory"
cc prefix inventory
cc exec ls /
cc exec uname -a

# clear the prefix so later commands are not grouped
clear cc prefix
cc commands

# wait for the responses: clients check in every five seconds
shell sleep 10

# read the responses for every command with the prefix
cc responses inventory
